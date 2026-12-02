package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

// Admin handlers that write repo or credential state, or branch on the
// content backend, are gated on the migration lock like syncs.

func adminReq(t *testing.T, deps *api.Deps, method, url, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Authorization", bearerHeader(t, deps, "root", "root@x.com", true))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	return rr
}

// seedNativeContent writes one snapshot for g1 directly, as an import does
// before its flip.
func seedNativeContent(t *testing.T, deps *api.Deps) {
	t.Helper()
	cs, err := deps.Content(context.Background(), "g1")
	require.NoError(t, err)
	_, err = cs.Commit(context.Background(), "g1", []contentstore.Change{{Path: "a.md", Content: []byte("secret note")}}, "u1", "Imported from x", false)
	require.NoError(t, err)
	require.Equal(t, int64(1), snapshotHead(t, deps, "g1"))
}

// noNativeContent captures g1's content store while the repo row exists
// (the resolver needs it) and returns a check that neither the snapshot rows
// nor the stored manifest survive.
func noNativeContent(t *testing.T, deps *api.Deps) func() {
	t.Helper()
	blobs, err := deps.Resolver.ContentStoreFor(context.Background(), "g1")
	require.NoError(t, err)
	return func() {
		t.Helper()
		require.Equal(t, int64(0), snapshotHead(t, deps, "g1"))
		m, err := blobs.Read("g1", "snapshots/1.json")
		require.NoError(t, err)
		require.Nil(t, m, "the imported manifest must be deleted with the repo")
	}
}

func TestDeleteRepo_503WhileMigrating(t *testing.T) {
	deps, _ := newCommentGateDeps(t)
	require.True(t, api.MigratingRepos.Acquire("g1", 0))
	rr := adminReq(t, deps, "DELETE", "/api/admin/repos/g1", "")
	api.MigratingRepos.Release("g1")
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "repo is migrating")
	r, err := deps.Store.GetRepo(context.Background(), "g1")
	require.NoError(t, err)
	require.NotNil(t, r)
}

// The delete loaded a git row; the import flipped the repo while the delete
// waited. The native content must still be deleted.
func TestDeleteRepo_staleRowStillDeletesNativeContent(t *testing.T) {
	deps, _ := newCommentGateDeps(t)
	seedNativeContent(t, deps)
	check := noNativeContent(t, deps)
	defer api.SetAfterRepoWriteBeginHook(func(id string) {
		require.NoError(t, deps.Store.SetContentBackend(context.Background(), id, "native"))
	})()
	rr := adminReq(t, deps, "DELETE", "/api/admin/repos/g1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	check()
}

// Leftovers of a crashed import on a repo still on git go with the repo.
func TestDeleteRepo_removesContentRegardlessOfBackend(t *testing.T) {
	deps, _ := newCommentGateDeps(t)
	seedNativeContent(t, deps)
	check := noNativeContent(t, deps)
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
	rr := adminReq(t, deps, "DELETE", "/api/admin/repos/g1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	check()
}

func TestUpdateRepo_503WhileMigrating(t *testing.T) {
	deps, bare := newCommentGateDeps(t)
	require.True(t, api.MigratingRepos.Acquire("g1", 0))
	rr := adminReq(t, deps, "PUT", "/api/admin/repos/g1", `{"name":"G","remote_url":"https://other.invalid/r.git","username":"u","password":"p","default_branch":"main"}`)
	api.MigratingRepos.Release("g1")
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	r, err := deps.Store.GetRepo(context.Background(), "g1")
	require.NoError(t, err)
	require.Equal(t, bare, r.RemoteURL, "the remote must not change under a running import")
}

// The update loaded a git row; the repo became native while it waited. Git
// credentials must not be written onto the native repo.
func TestUpdateRepo_staleRowRoutesNativeAfterBegin(t *testing.T) {
	deps, _ := newCommentGateDeps(t)
	defer api.SetAfterRepoWriteBeginHook(func(id string) {
		require.NoError(t, deps.Store.SetContentBackend(context.Background(), id, "native"))
	})()
	rr := adminReq(t, deps, "PUT", "/api/admin/repos/g1", `{"name":"G","remote_url":"https://other.invalid/r.git","username":"u","password":"p","default_branch":"main"}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	r, err := deps.Store.GetRepo(context.Background(), "g1")
	require.NoError(t, err)
	require.Empty(t, r.EncryptedCreds, "no git credentials on a native repo")
	require.NotEqual(t, "https://other.invalid/r.git", r.RemoteURL)
}

// Every other handler that writes git-credential or repo state for a git
// repo refuses while the repo is migrating.
func TestGitStateWriters_503WhileMigrating(t *testing.T) {
	deps, _ := newCommentGateDeps(t)
	enc, err := auth.EncryptCreds(deps.Config.SecretKey, `{"username":"bob","password":"tok"}`)
	require.NoError(t, err)
	require.NoError(t, deps.Store.UpsertUserCredential(context.Background(), "g1", "u2", enc, "", ""))

	editor := func(method, url, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", bearerHeader(t, deps, "u2", "bob@x.com", false))
		rr := httptest.NewRecorder()
		api.BuildRouter(deps).ServeHTTP(rr, req)
		return rr
	}
	cases := map[string]func() *httptest.ResponseRecorder{
		"set git credential": func() *httptest.ResponseRecorder {
			return editor("PUT", "/api/repos/g1/git-credential", `{"username":"x","token":"y"}`)
		},
		"delete git credential": func() *httptest.ResponseRecorder { return editor("DELETE", "/api/repos/g1/git-credential", "") },
		"verify git credential": func() *httptest.ResponseRecorder { return editor("POST", "/api/repos/g1/git-credential/verify", "") },
		"strict credentials": func() *httptest.ResponseRecorder {
			return adminReq(t, deps, "PUT", "/api/admin/repos/g1/strict-credentials", `{"strict":true}`)
		},
		"storage assignment": func() *httptest.ResponseRecorder {
			return adminReq(t, deps, "PUT", "/api/admin/repos/g1/storage", `{"storage_destination_id":"d1"}`)
		},
		"legacy import": func() *httptest.ResponseRecorder { return adminReq(t, deps, "POST", "/api/admin/repos/g1/import", "") },
	}
	require.True(t, api.MigratingRepos.Acquire("g1", 0))
	defer api.MigratingRepos.Release("g1")
	for name, call := range cases {
		rr := call()
		require.Equal(t, http.StatusServiceUnavailable, rr.Code, "%s: %s", name, rr.Body.String())
		require.Contains(t, rr.Body.String(), "repo is migrating", name)
	}
	_, ok, err := deps.Store.GetUserCredentialSecret(context.Background(), "g1", "u2")
	require.NoError(t, err)
	require.True(t, ok, "the credential was not deleted")
}
