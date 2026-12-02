package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/db"
	"github.com/pubobs/backend/internal/model"
	"github.com/pubobs/backend/internal/store"
	"github.com/stretchr/testify/require"
)

func TestAdminCreateRepo_nativeWhenNoRemoteURL(t *testing.T) {
	deps := newNativeDeps(t)
	require.Nil(t, deps.Cache)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "ua1", "ua1@x.com", "UA")
	deps.Store.SetUserAdmin(ctx, "ua1", true)

	body := `{"name":"Native","username":"ignored","password":"ignored","default_branch":"dev"}`
	req := httptest.NewRequest("POST", "/api/admin/repos", strings.NewReader(body))
	req.Header.Set("Authorization", bearerHeaderUserAdmin(t, deps, "ua1", "ua1@x.com"))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var resp map[string]string
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	require.Equal(t, "Native", resp["name"])

	repo, err := deps.Store.GetRepo(ctx, resp["id"])
	require.NoError(t, err)
	require.Equal(t, "native", repo.ContentBackend)
	require.Equal(t, "", repo.RemoteURL)
	require.Equal(t, "", repo.EncryptedCreds)
	require.NotNil(t, repo.OwnerUserID)
	require.Equal(t, "ua1", *repo.OwnerUserID)
	role, err := deps.Store.GetUserRole(ctx, "ua1", resp["id"])
	require.NoError(t, err)
	require.Equal(t, "admin", role)

	// name still required
	req = httptest.NewRequest("POST", "/api/admin/repos", strings.NewReader(`{"remote_url":""}`))
	req.Header.Set("Authorization", bearerHeaderUserAdmin(t, deps, "ua1", "ua1@x.com"))
	rr = httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func adminDo(t *testing.T, deps *api.Deps, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", bearerHeader(t, deps, "admin1", "admin@x.com", true))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	return rr
}

func TestAdminDeleteRepo_nativeDeletesContent(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Store.SetInstanceAdmin(ctx, "admin1", true)
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("# a")})
	nativeCommit(t, deps, contentstore.Change{Path: "b.md", Content: []byte("# b")})

	// A failing content store leaves everything in place and returns 502.
	realContent := deps.Content
	deps.Content = func(context.Context, string) (*contentstore.Store, error) {
		return nil, errors.New("boom")
	}
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/r1", "")
	require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
	repo, err := deps.Store.GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.NotNil(t, repo)
	head, err := deps.Store.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(2), head)

	deps.Content = realContent
	cs, err := deps.Content(ctx, "r1")
	require.NoError(t, err)
	_, _, err = cs.ReadFile(ctx, "r1", 0, "a.md")
	require.NoError(t, err)

	rr = adminDo(t, deps, "DELETE", "/api/admin/repos/r1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

	head, err = deps.Store.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(0), head)
	repo, _ = deps.Store.GetRepo(ctx, "r1")
	require.Nil(t, repo)
	for _, seq := range []int64{1, 2} {
		_, _, err = cs.ReadFile(ctx, "r1", seq, "a.md")
		require.Error(t, err, "seq %d", seq)
	}
}

func TestAssignRepoStorage_rejectedForNative(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	require.NoError(t, deps.Store.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "d1", Name: "d1", S3Endpoint: "127.0.0.1:1", S3Bucket: "b", S3Region: "us-east-1",
	}))
	rr := adminDo(t, deps, "PUT", "/api/admin/repos/r1/storage", `{"storage_destination_id":"d1"}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "native repos keep their storage destination in v1")
	repo, err := deps.Store.GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.Nil(t, repo.StorageDestinationID)
	require.Equal(t, "idle", repo.MigrationStatus)
}

func TestGitCredentialEndpoints_rejectNative(t *testing.T) {
	deps := newNativeDeps(t)
	require.Nil(t, deps.Cache)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Store.SetInstanceAdmin(ctx, "admin1", true)
	require.NoError(t, deps.Store.GrantAccess(ctx, "a3", "r1", "user", "u1", "admin"))
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/repos/r1/git-credential", ""},
		{"PUT", "/api/repos/r1/git-credential", `{"username":"u","token":"t"}`},
		{"DELETE", "/api/repos/r1/git-credential", ""},
		{"POST", "/api/repos/r1/git-credential/verify", ""},
		{"PUT", "/api/admin/repos/r1/strict-credentials", `{"strict":true}`},
		{"POST", "/api/admin/repos/r1/import", ""},
		{"PUT", "/api/admin/repos/r1", `{"name":"R","remote_url":"https://x/y.git","default_branch":"main"}`},
	} {
		var rr *httptest.ResponseRecorder
		if strings.HasPrefix(c.path, "/api/admin/") {
			rr = adminDo(t, deps, c.method, c.path, c.body)
		} else {
			rr = nativeReq(t, deps, "u1", c.method, c.path, c.body)
		}
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s %s: %s", c.method, c.path, rr.Body.String())
		require.Contains(t, rr.Body.String(), "do not apply to native repos", "%s %s", c.method, c.path)
	}
}

func TestListRepos_includesContentBackend(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
	require.NoError(t, err)
	deps.Store.GrantAccess(ctx, "a9", "g1", "user", "u1", "reader")
	rr := nativeReq(t, deps, "u1", "GET", "/api/repos", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out []map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&out))
	got := map[string]any{}
	for _, r := range out {
		got[r["id"].(string)] = r["content_backend"]
	}
	require.Equal(t, map[string]any{"r1": "native", "g1": "git"}, got)
}

func TestAdminUpdateRepo_nativeRejectsCredentialFields(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Store.SetInstanceAdmin(ctx, "admin1", true)
	for _, body := range []string{
		`{"name":"R","username":"u"}`,
		`{"name":"R","password":"p"}`,
		`{"name":"R","remote_url":"https://x/y.git"}`,
	} {
		rr := adminDo(t, deps, "PUT", "/api/admin/repos/r1", body)
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", body, rr.Body.String())
	}
	// a plain rename works and keeps EncryptedCreds empty
	rr := adminDo(t, deps, "PUT", "/api/admin/repos/r1", `{"name":"Renamed","default_branch":"main"}`)
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	repo, err := deps.Store.GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "Renamed", repo.Name)
	require.Equal(t, "", repo.EncryptedCreds)
}

func TestAdminDeleteRepo_nativeNilContentIs502(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Store.SetInstanceAdmin(ctx, "admin1", true)
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("# a")})
	deps.Content = nil
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/r1", "")
	require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
	repo, err := deps.Store.GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.NotNil(t, repo)
	head, err := deps.Store.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(1), head)
}

func TestAdminDeleteRepo_lookupErrorDeletesNothing(t *testing.T) {
	deps := newTestDeps(t)
	path := filepath.Join(t.TempDir(), "p.db")
	d, err := db.Open(path)
	require.NoError(t, err)
	ctx := context.Background()
	st := store.New(d)
	_, err = st.CreateRepo(ctx, "r1", "R", "", "", "main")
	require.NoError(t, err)
	require.NoError(t, st.SetContentBackend(ctx, "r1", "native"))
	require.NoError(t, d.Close()) // every lookup now errors
	deps.Store = st
	deps.Content = func(context.Context, string) (*contentstore.Store, error) {
		t.Fatal("content store must not be touched when the lookup fails")
		return nil, nil
	}
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/r1", "")
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())

	d2, err := db.Open(path)
	require.NoError(t, err)
	defer d2.Close()
	repo, err := store.New(d2).GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.NotNil(t, repo)
}

func TestAdminDeleteRepo_missingRepoIs404(t *testing.T) {
	deps := newTestDeps(t)
	deps.Store.UpsertUser(context.Background(), "admin1", "admin@x.com", "Admin")
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/nope", "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}

func TestAdminDeleteRepo_gitUnchanged(t *testing.T) {
	deps := newTestDeps(t)
	require.Nil(t, deps.Cache)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Content = func(context.Context, string) (*contentstore.Store, error) {
		t.Fatal("git delete must not touch the content store")
		return nil, nil
	}
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
	require.NoError(t, err)
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/g1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	repo, _ := deps.Store.GetRepo(ctx, "g1")
	require.Nil(t, repo)
}
