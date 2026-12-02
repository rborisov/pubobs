package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A repo's storage destination can change only while it has no stored
// versions (snapshot head 0), whatever its backend: snapshot content is not
// migrated, so moving a repo with history would strand it.
func TestAssignRepoStorage_onlyWithoutStoredVersions(t *testing.T) {
	const stuck = "this repository already has stored versions; its storage destination can no longer be changed"
	setup := func(t *testing.T) *api.Deps {
		deps := newNativeDeps(t)
		ctx := context.Background()
		deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
		require.NoError(t, deps.Store.CreateStorageDestination(ctx, &model.StorageDestination{
			ID: "d1", Name: "d1", S3Endpoint: "127.0.0.1:1", S3Bucket: "b", S3Region: "us-east-1",
		}))
		deps.Resolver = newTestResolver(t, deps) // picks up d1
		_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
		require.NoError(t, err)
		return deps
	}
	waitIdle := func(t *testing.T, deps *api.Deps, id string) {
		require.Eventually(t, func() bool {
			r, err := deps.Store.GetRepo(context.Background(), id)
			return err == nil && r != nil && r.MigrationStatus != "running"
		}, 2*time.Second, 10*time.Millisecond)
	}
	assertDest := func(t *testing.T, deps *api.Deps, id string, want *string) {
		r, err := deps.Store.GetRepo(context.Background(), id)
		require.NoError(t, err)
		if want == nil {
			require.Nil(t, r.StorageDestinationID)
		} else {
			require.NotNil(t, r.StorageDestinationID)
			require.Equal(t, *want, *r.StorageDestinationID)
		}
	}
	d1 := "d1"

	t.Run("native without versions is assignable", func(t *testing.T) {
		deps := setup(t)
		rr := adminDo(t, deps, "PUT", "/api/admin/repos/r1/storage", `{"storage_destination_id":"d1"}`)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		assertDest(t, deps, "r1", &d1)
		waitIdle(t, deps, "r1")
	})
	t.Run("native with versions is fixed", func(t *testing.T) {
		deps := setup(t)
		nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("a")})
		rr := adminDo(t, deps, "PUT", "/api/admin/repos/r1/storage", `{"storage_destination_id":"d1"}`)
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		require.Contains(t, rr.Body.String(), stuck)
		assertDest(t, deps, "r1", nil)
		r, _ := deps.Store.GetRepo(context.Background(), "r1")
		require.Equal(t, "idle", r.MigrationStatus)
	})
	t.Run("git with leftover native versions is fixed", func(t *testing.T) {
		deps := setup(t)
		require.NoError(t, deps.Store.AppendSnapshot(context.Background(),
			model.SnapshotRow{RepoID: "g1", Seq: 1, AuthorUserID: "u", Message: "m"}))
		rr := adminDo(t, deps, "PUT", "/api/admin/repos/g1/storage", `{"storage_destination_id":"d1"}`)
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		require.Contains(t, rr.Body.String(), stuck)
		assertDest(t, deps, "g1", nil)
	})
	t.Run("git without versions is assignable", func(t *testing.T) {
		deps := setup(t)
		rr := adminDo(t, deps, "PUT", "/api/admin/repos/g1/storage", `{"storage_destination_id":"d1"}`)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		assertDest(t, deps, "g1", &d1)
		waitIdle(t, deps, "g1")
	})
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

// corruptLookupDeps returns deps whose Store works normally for writes but
// whose GetRepo("r1") fails: a non-numeric value in an integer column makes
// scanRepo error, while DELETE FROM repos still succeeds. r1 is native with
// one committed snapshot.
func corruptLookupDeps(t *testing.T) (*api.Deps, *sql.DB) {
	t.Helper()
	deps := newTestDeps(t)
	d, err := db.Open(filepath.Join(t.TempDir(), "p.db"))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()
	deps.Store = store.New(d)
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	_, err = deps.Store.CreateRepo(ctx, "r1", "R", "", "", "main")
	require.NoError(t, err)
	require.NoError(t, deps.Store.SetContentBackend(ctx, "r1", "native"))
	require.NoError(t, deps.Store.AppendSnapshot(ctx, model.SnapshotRow{RepoID: "r1", Seq: 1, AuthorUserID: "u", Message: "m"}))
	_, err = d.Exec(`UPDATE repos SET migration_total='not-a-number' WHERE id='r1'`)
	require.NoError(t, err)
	_, err = deps.Store.GetRepo(ctx, "r1")
	require.Error(t, err, "precondition: lookup must fail")
	deps.Content = func(context.Context, string) (*contentstore.Store, error) {
		t.Fatal("content store must not be touched when the lookup fails")
		return nil, nil
	}
	return deps, d
}

func countRows(t *testing.T, d *sql.DB, q string) int {
	t.Helper()
	var n int
	require.NoError(t, d.QueryRow(q).Scan(&n))
	return n
}

func TestAdminDeleteRepo_lookupErrorDeletesNothing(t *testing.T) {
	deps, d := corruptLookupDeps(t)
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/r1", "")
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	require.Equal(t, 1, countRows(t, d, `SELECT COUNT(*) FROM repos WHERE id='r1'`))
	require.Equal(t, 1, countRows(t, d, `SELECT COUNT(*) FROM repo_snapshots WHERE repo_id='r1'`))
}

func TestRejectNativeRepo_lookupErrorDoesNotFallThrough(t *testing.T) {
	deps, d := corruptLookupDeps(t)
	rr := adminDo(t, deps, "PUT", "/api/repos/r1/git-credential", `{"username":"u","token":"t"}`)
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	require.Equal(t, 0, countRows(t, d, `SELECT COUNT(*) FROM repo_user_credentials`))
	rr = adminDo(t, deps, "PUT", "/api/admin/repos/r1/strict-credentials", `{"strict":true}`)
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
}

func TestAdminDeleteRepo_missingRepoIs404(t *testing.T) {
	deps := newTestDeps(t)
	deps.Store.UpsertUser(context.Background(), "admin1", "admin@x.com", "Admin")
	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/nope", "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}

// A git repo's delete also clears the native content store: it can hold
// leftovers of a failed or crashed import (controller ruling, Task 9a). A
// content-store failure keeps every row so the delete can be retried.
func TestAdminDeleteRepo_gitAlsoClearsContentStore(t *testing.T) {
	deps := newTestDeps(t)
	require.Nil(t, deps.Cache)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	resolver := newTestResolver(t, deps)
	deps.Content = func(ctx context.Context, repoID string) (*contentstore.Store, error) {
		blobs, err := resolver.ContentStoreFor(ctx, repoID)
		if err != nil {
			return nil, err
		}
		return contentstore.New(blobs, deps.Store), nil
	}
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
	require.NoError(t, err)
	cs, err := deps.Content(ctx, "g1")
	require.NoError(t, err)
	_, err = cs.Commit(ctx, "g1", []contentstore.Change{{Path: "a.md", Content: []byte("leftover")}}, "u1", "crashed import", false)
	require.NoError(t, err)
	blobs, err := resolver.ContentStoreFor(ctx, "g1")
	require.NoError(t, err)

	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/g1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	repo, _ := deps.Store.GetRepo(ctx, "g1")
	require.Nil(t, repo)
	h, err := deps.Store.SnapshotHead(ctx, "g1")
	require.NoError(t, err)
	require.Equal(t, int64(0), h)
	m, err := blobs.Read("g1", "snapshots/1.json")
	require.NoError(t, err)
	require.Nil(t, m, "import leftovers of a git repo are deleted with it")
}

// A git repo whose storage destination cannot be resolved (unavailable or
// misconfigured) is still deletable: it can hold at most import leftovers.
func TestAdminDeleteRepo_gitDeletableWhenContentStoreUnavailable(t *testing.T) {
	deps := newTestDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	deps.Content = func(context.Context, string) (*contentstore.Store, error) {
		return nil, errors.New("content store down")
	}
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
	require.NoError(t, err)

	rr := adminDo(t, deps, "DELETE", "/api/admin/repos/g1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	repo, _ := deps.Store.GetRepo(ctx, "g1")
	require.Nil(t, repo)
}

// A destination missing from the resolver's map (created after it was built,
// or failed to build) fails content resolution closed: a native repo's reads
// and delete error out instead of seeing an empty local store, while a git
// repo stays deletable.
func TestContentStore_unavailableDestinationFailsClosed(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("# a")})
	require.NoError(t, deps.Store.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "late", Name: "late", S3Endpoint: "127.0.0.1:1", S3Bucket: "b", S3Region: "us-east-1",
	}))
	late := "late"
	require.NoError(t, deps.Store.SetRepoStorageDestination(ctx, "r1", &late))
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", "https://x/g.git", "", "main")
	require.NoError(t, err)
	require.NoError(t, deps.Store.SetRepoStorageDestination(ctx, "g1", &late))

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/files", "")
	require.GreaterOrEqual(t, rr.Code, 500, "native read must not see an empty local store: %s", rr.Body.String())

	rr = adminDo(t, deps, "DELETE", "/api/admin/repos/r1", "")
	require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
	repo, err := deps.Store.GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.NotNil(t, repo, "native repo kept")
	require.Equal(t, int64(1), snapshotHead(t, deps, "r1"))

	rr = adminDo(t, deps, "DELETE", "/api/admin/repos/g1", "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
}
