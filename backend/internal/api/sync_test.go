package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

func newBareRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bare := filepath.Join(dir, "remote.git")
	require.NoError(t, exec.Command("git", "init", "--bare", bare).Run())
	return bare
}

func seedBareRepo(t *testing.T, bareURL string) {
	t.Helper()
	seedBareRepoWithFiles(t, bareURL, map[string]string{"hello.md": "# Hello"})
}

func seedBareRepoWithFiles(t *testing.T, bareURL string, files map[string]string) {
	t.Helper()
	work := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@x.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@x.com",
		)
		require.NoError(t, cmd.Run())
	}
	run("clone", bareURL, ".")
	for path, content := range files {
		full := filepath.Join(work, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0644))
	}
	run("add", ".")
	run("commit", "-m", "initial")
	run("push", "origin", "HEAD:main")
}

func newTestDepsWithCache(t *testing.T) *api.Deps {
	t.Helper()
	deps := newTestDeps(t)
	deps.Cache = gitcache.NewCache(t.TempDir())
	deps.Resolver = newTestResolver(t, deps)
	return deps
}

func TestHandleSync(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[{"path":"notes/hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{"tags":["test"]}}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	require.NotEmpty(t, resp["commit_sha"])
	noteKeys, _ := resp["note_keys"].(map[string]any)
	require.NotEmpty(t, noteKeys["notes/hello.md"])
}

func TestHandleSync_emptyRepo(t *testing.T) {
	bareURL := newBareRepo(t) // bare repo with NO initial commit

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Empty Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[{"path":"notes/hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{}}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	require.NotEmpty(t, resp["commit_sha"])
}

// TestHandleSync_staleCritCacheDoesNotBlockHealthySync is the core
// regression test for a real incident: the periodic eviction job's cached
// system_health row said "crit" from a stale prior computation (it only
// refreshes once per PUBOBS_CACHE_CHECK_INTERVAL, default 1h), but the disk
// is actually healthy right now (the test cache dir is a normal temp dir).
// handleSync must check disk space live rather than trust that stale cached
// row, so the sync must succeed here, not be rejected with 507.
func TestHandleSync_staleCritCacheDoesNotBlockHealthySync(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	// Simulate a stale "crit" reading left behind by a prior eviction cycle,
	// from back when disk really was low — nothing has refreshed it since.
	require.NoError(t, deps.Store.UpsertHealth(ctx, 1.0, 100, "crit", nil))
	h, err := deps.Store.GetHealth(ctx)
	require.NoError(t, err)
	require.Equal(t, "crit", h.DiskStatus, "sanity check: stale cache must actually say crit")

	payload := `{"files":[{"path":"notes/hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{}}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "sync must not be rejected on stale cached crit status when live disk is healthy: %s", rr.Body.String())
}

func TestHandleSync_insufficientRole(t *testing.T) {
	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", "https://x.com/r.git", "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "reader")

	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(`{"files":[]}`))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusForbidden, rr.Code)
}

// TestHandleSync_noteKeysIdempotent verifies handleSync returns a note_keys
// entry for each synced file, and that syncing the same file again returns
// the SAME key rather than rotating it — GetOrCreateNoteKey is idempotent
// per-note, and the sync response must reflect that so the plugin can safely
// cache and reuse the key across syncs.
func TestHandleSync_noteKeysIdempotent(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[{"path":"notes/hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{}}]}`

	doSync := func() map[string]any {
		req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
		req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
		rr := httptest.NewRecorder()
		api.BuildRouter(deps).ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp map[string]any
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
		return resp
	}

	resp1 := doSync()
	noteKeys1, _ := resp1["note_keys"].(map[string]any)
	key1, _ := noteKeys1["notes/hello.md"].(string)
	require.NotEmpty(t, key1)

	resp2 := doSync()
	noteKeys2, _ := resp2["note_keys"].(map[string]any)
	key2, _ := noteKeys2["notes/hello.md"].(string)
	require.Equal(t, key1, key2, "repeated syncs of the same note must return the same key")
}

// TestHandleSync_deletedPathsRemovedFromGitAndDB is the end-to-end
// regression test for a bug where a sync's deleted_paths only removed the
// note's DB row and render-store blob, never the underlying .md file in the
// repo's git storage — so a "deleted" note kept reappearing to every client
// that pulled, because it was never actually gone from the remote.
func TestHandleSync_deletedPathsRemovedFromGitAndDB(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	// First sync the note in so it has a DB row to delete.
	createPayload := `{"files":[{"path":"hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{}}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(createPayload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	note, err := deps.Store.UpsertNote(ctx, "r1", "hello.md")
	require.NoError(t, err)
	require.NotNil(t, note)

	// Now sync again with hello.md listed as deleted, and no files.
	deletePayload := `{"files":[],"deleted_paths":["hello.md"]}`
	req = httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(deletePayload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr = httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	entries, err := deps.Cache.ListFiles(ctx, mustGetRepo(t, deps, "r1"), "")
	require.NoError(t, err)
	var paths []string
	for _, e := range entries {
		paths = append(paths, e.Path)
	}
	require.NotContains(t, paths, "hello.md", "deleted_paths must be removed from the repo's git storage")

	gotNote, err := deps.Store.GetNote(ctx, "r1", "hello.md")
	require.NoError(t, err)
	require.Nil(t, gotNote, "deleted_paths must remove the note's DB row")
}

// TestHandleSync_strictRejectsWhenNoUserCredential verifies that when a repo
// has strict_credentials enabled, an editor who has not configured their own
// (user, repo) git credential is rejected with 403 rather than silently
// falling back to the owner's service credential.
func TestHandleSync_strictRejectsWhenNoUserCredential(t *testing.T) {
	deps := newTestDeps(t)
	ctx := context.Background()
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)
	deps.Store.UpsertUser(ctx, "u1", "u1@x.com", "User One")
	deps.Store.CreateRepo(ctx, "r1", "R", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")
	require.NoError(t, deps.Store.SetRepoStrictCredentials(ctx, "r1", true)) // strict, no user cred

	body := strings.NewReader(`{"files":[{"path":"n.md","md_content":"# hi"}],"assets":[],"deleted_paths":[]}`)
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "u1@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "credential")
}

// TestHandleSync_usesStoredGitIdentityAsAuthor verifies handleSync prefers
// the syncing user's stored (repo, user) git credential identity
// (git_name/git_email) as the commit author over their plain account
// name/email, once one has been configured via PUT .../git-credential.
// Mirrors the Phase-1 attribution-test approach (TestCache_Sync_authoredByUser
// in gitcache/cache_test.go): read the pushed commit's %an/%ae, here off the
// bare remote handleSync actually pushed to.
func TestHandleSync_usesStoredGitIdentityAsAuthor(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	// Configure a git credential for u1 on r1 with a distinct git identity
	// (username/token are irrelevant here — the bare-repo remote has no auth
	// gate — only git_name/git_email matter for this test).
	credBody := strings.NewReader(`{"username":"u1","token":"tok","git_name":"Custom","git_email":"custom@x.com"}`)
	credReq := httptest.NewRequest("PUT", "/api/repos/r1/git-credential", credBody)
	credReq.Header.Set("Content-Type", "application/json")
	credReq.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	credRR := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(credRR, credReq)
	require.Equal(t, http.StatusOK, credRR.Code, credRR.Body.String())

	payload := `{"files":[{"path":"notes/hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{}}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	an, err := exec.Command("git", "-C", bareURL, "log", "-1", "--format=%an").Output()
	require.NoError(t, err)
	ae, err := exec.Command("git", "-C", bareURL, "log", "-1", "--format=%ae").Output()
	require.NoError(t, err)
	require.Equal(t, "Custom", strings.TrimSpace(string(an)), "commit author must use the stored git credential's git_name, not the account name")
	require.Equal(t, "custom@x.com", strings.TrimSpace(string(ae)), "commit author email must use the stored git credential's git_email, not the account email")
}

func mustGetRepo(t *testing.T, deps *api.Deps, repoID string) *model.Repo {
	t.Helper()
	repo, err := deps.Store.GetRepo(context.Background(), repoID)
	require.NoError(t, err)
	require.NotNil(t, repo)
	return repo
}

func TestHandleSync_writesAssetsToAssetStore(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()

	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[{"path":"notes/hello.md","md_content":"# Hello","encrypted_html":"dGVzdCBlbmNyeXB0ZWQgaHRtbA==","frontmatter":{}}],` +
		`"assets":[{"path":"img.png","content":"` + base64.StdEncoding.EncodeToString([]byte("pngbytes")) + `"}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	astore, err := deps.Resolver.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	data, err := astore.Read("r1", "img.png")
	require.NoError(t, err)
	require.Equal(t, []byte("pngbytes"), data)
}

// A data file must reach git in the same commit as the notes, while creating
// none of the note-side state: no note row (it would appear in the notes list
// and the reader), no note key, no render blob.
func TestHandleSync_dataFilesReachGitButAreNotNotes(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[{"path":"note.md","md_content":"# Note","encrypted_html":"dGVzdA=="}],` +
		`"data_files":[{"path":"data/table.csv","content":"a,b\n1,2\n"},` +
		`{"path":"views/tasks.base","content":"filters:\n  - done\n"}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var resp struct {
		CommitSHA    string                     `json:"commit_sha"`
		NoteKeys     map[string]string          `json:"note_keys"`
		SkippedPaths []gitcache.SkippedDataFile `json:"skipped_paths"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	require.NotEmpty(t, resp.CommitSHA)
	require.Contains(t, resp.NoteKeys, "note.md")
	require.NotContains(t, resp.NoteKeys, "data/table.csv", "data files never get note keys")
	require.NotContains(t, resp.NoteKeys, "views/tasks.base")
	require.NotNil(t, resp.SkippedPaths, "skipped_paths must serialize as [] not null when nothing is skipped")
	require.Empty(t, resp.SkippedPaths)

	// Present in git, with byte-exact content.
	list, err := deps.Cache.ListDataFiles(ctx, mustGetRepo(t, deps, "r1"), "",
		[]string{"csv", "base"}, 5<<20)
	require.NoError(t, err)
	got := map[string]string{}
	for _, f := range list.Files {
		got[f.Path] = f.Content
	}
	require.Equal(t, "a,b\n1,2\n", got["data/table.csv"])
	require.Equal(t, "filters:\n  - done\n", got["views/tasks.base"])

	// Absent from the note tables.
	for _, p := range []string{"data/table.csv", "views/tasks.base"} {
		note, err := deps.Store.GetNote(ctx, "r1", p)
		require.NoError(t, err)
		require.Nil(t, note, "%s must not have a note row", p)
	}
}

// deleted_paths already covers data files: the working-tree removal is shared,
// and the note-row/render-blob deletions are no-ops for a path that never had
// either.
func TestHandleSync_deletesDataFiles(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepoWithFiles(t, bareURL, map[string]string{
		"hello.md":  "# Hello",
		"table.csv": "a,b\n",
	})

	deps := newTestDepsWithCache(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[],"deleted_paths":["table.csv"]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	list, err := deps.Cache.ListDataFiles(ctx, mustGetRepo(t, deps, "r1"), "", []string{"csv"}, 5<<20)
	require.NoError(t, err)
	require.Empty(t, list.Files, "the data file must be gone from git")
}

// A data file path is validated exactly like a note path.
func TestHandleSync_rejectsTraversalInDataFiles(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	payload := `{"files":[],"data_files":[{"path":"../../escaped.csv","content":"x"}]}`
	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "invalid path")
}

// A .md path sent as a data file must be refused. The data-file write bypasses
// the note pipeline entirely, so accepting one would put new content in git
// while the note row, snapshot and render blob keep the old content — the
// reader and the repo would disagree permanently. Worse, when the same path
// appears in both lists, the data-file entry is appended to cacheFiles last and
// silently overwrites the note's. The plugin drops .md client-side and the list
// endpoint refuses an "md" extension; only this handler was missing the rule,
// so any non-plugin client with editor role could do it.
func TestHandleSync_rejectsMarkdownAsDataFile(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	for _, path := range []string{"notes/a.md", "notes/A.MD"} {
		payload := `{"files":[{"path":"notes/a.md","md_content":"# Note","encrypted_html":"dGVzdA=="}],` +
			`"data_files":[{"path":"` + path + `","content":"hijacked"}]}`
		req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(payload))
		req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
		rr := httptest.NewRecorder()
		api.BuildRouter(deps).ServeHTTP(rr, req)

		require.Equal(t, http.StatusBadRequest, rr.Code, "path %q: %s", path, rr.Body.String())
		require.Contains(t, rr.Body.String(), path)
	}

	// Nothing was committed: the whole request is refused, not partially applied.
	note, err := deps.Store.GetNote(ctx, "r1", "notes/a.md")
	require.NoError(t, err)
	require.Nil(t, note)
	out, err := exec.Command("git", "-C", bareURL, "show", "HEAD:notes/a.md").CombinedOutput()
	require.Error(t, err, "notes/a.md must not exist in git: %s", out)
}

// An oversized data file is dropped from the commit rather than failing the
// whole sync, but the client must be told: the response's skipped_paths is
// the only signal that a file it sent never reached git.
func TestHandleSync_skipsOversizedDataFile(t *testing.T) {
	bareURL := newBareRepo(t)
	seedBareRepo(t, bareURL)

	deps := newTestDepsWithCache(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.CreateRepo(ctx, "r1", "Test Repo", bareURL, "", "main")
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "editor")

	huge := strings.Repeat("a", gitcache.MaxDataFileBytes+1)
	body, err := json.Marshal(map[string]any{
		"files": []map[string]any{
			{"path": "note.md", "md_content": "# Note", "encrypted_html": "dGVzdA=="},
		},
		"data_files": []map[string]any{
			{"path": "data/huge.csv", "content": huge},
		},
	})
	require.NoError(t, err)

	req := httptest.NewRequest("POST", "/api/repos/r1/sync", strings.NewReader(string(body)))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var resp struct {
		CommitSHA    string                     `json:"commit_sha"`
		NoteKeys     map[string]string          `json:"note_keys"`
		SkippedPaths []gitcache.SkippedDataFile `json:"skipped_paths"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	require.NotEmpty(t, resp.CommitSHA)
	require.Contains(t, resp.NoteKeys, "note.md", "the rest of the sync still commits")

	require.Len(t, resp.SkippedPaths, 1)
	require.Equal(t, "data/huge.csv", resp.SkippedPaths[0].Path)
	require.Equal(t, "too_large", resp.SkippedPaths[0].Reason)
	require.Equal(t, int64(gitcache.MaxDataFileBytes+1), resp.SkippedPaths[0].Size)

	// The note reached git (ListDataFiles always excludes .md, so check the
	// bare repo directly)...
	noteContent, err := exec.Command("git", "-C", bareURL, "show", "HEAD:note.md").Output()
	require.NoError(t, err)
	require.Equal(t, "# Note", strings.TrimSpace(string(noteContent)))

	// ...but the oversized data file did not.
	list, err := deps.Cache.ListDataFiles(ctx, mustGetRepo(t, deps, "r1"), "", []string{"csv"}, 5<<20)
	require.NoError(t, err)
	for _, f := range list.Files {
		require.NotEqual(t, "data/huge.csv", f.Path, "oversized data file must not reach git")
	}
}

// --- native mode ---------------------------------------------------------

type nativeSyncResp struct {
	CommitSHA    string            `json:"commit_sha"`
	Seq          int64             `json:"seq"`
	NoteKeys     map[string]string `json:"note_keys"`
	Error        string            `json:"error"`
	Paths        []string          `json:"paths"`
	SkippedPaths []any             `json:"skipped_paths"`
}

func nativeSync(t *testing.T, deps *api.Deps, body string) (*httptest.ResponseRecorder, nativeSyncResp) {
	t.Helper()
	rr := nativeReq(t, deps, "u2", "POST", "/api/repos/r1/sync", body)
	var resp nativeSyncResp
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), rr.Body.String())
	return rr, resp
}

func nativeHead(t *testing.T, deps *api.Deps) *contentstore.Manifest {
	t.Helper()
	cs, err := deps.Content(context.Background(), "r1")
	require.NoError(t, err)
	m, err := cs.Head(context.Background(), "r1")
	require.NoError(t, err)
	return m
}

func nativeHeadContent(t *testing.T, deps *api.Deps, path string) (string, bool) {
	t.Helper()
	m := nativeHead(t, deps)
	if _, ok := m.Find(path); !ok {
		return "", false
	}
	cs, err := deps.Content(context.Background(), "r1")
	require.NoError(t, err)
	data, _, err := cs.ReadFile(context.Background(), "r1", m.Seq, path)
	require.NoError(t, err)
	return string(data), true
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestSync_nativeWritesSnapshotAndNote(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()

	body := `{"versioned":true,` +
		`"files":[{"path":"n.md","md_content":"# N\n[[other]]","encrypted_html":"` + b64("enc-html") + `","frontmatter":{"tags":["x"]},"base_ver":""}],` +
		`"assets":[{"path":"img.png","content":"` + b64("pngbytes") + `","base_ver":""}],` +
		`"data_files":[{"path":"t.csv","content":"a,b\n","base_ver":""}]}`
	rr, resp := nativeSync(t, deps, body)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, int64(1), resp.Seq)
	require.Equal(t, "1", resp.CommitSHA)
	require.NotEmpty(t, resp.NoteKeys["n.md"])
	require.NotContains(t, resp.NoteKeys, "t.csv")

	// content store head holds all three, byte-exact
	got, ok := nativeHeadContent(t, deps, "n.md")
	require.True(t, ok)
	require.Equal(t, "# N\n[[other]]", got)
	got, ok = nativeHeadContent(t, deps, "img.png")
	require.True(t, ok)
	require.Equal(t, "pngbytes", got)
	got, ok = nativeHeadContent(t, deps, "t.csv")
	require.True(t, ok)
	require.Equal(t, "a,b\n", got)

	// note row + snapshot with seq, no git sha
	note, err := deps.Store.GetNote(ctx, "r1", "n.md")
	require.NoError(t, err)
	require.NotNil(t, note)
	snap, err := deps.Store.GetSnapshot(ctx, note.ID)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.Equal(t, int64(1), snap.Seq)
	require.Empty(t, snap.GitCommitSHA)
	require.Contains(t, snap.MetadataJSON, "other")

	// data files never become notes
	dn, err := deps.Store.GetNote(ctx, "r1", "t.csv")
	require.NoError(t, err)
	require.Nil(t, dn)

	// render blob and asset store (public reader serves assets from it)
	rstore, err := deps.Resolver.RenderStoreFor(ctx, "r1")
	require.NoError(t, err)
	rb, err := rstore.Read("r1", "n.md")
	require.NoError(t, err)
	require.Equal(t, "enc-html", string(rb))
	astore, err := deps.Resolver.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	ab, err := astore.Read("r1", "img.png")
	require.NoError(t, err)
	require.Equal(t, "pngbytes", string(ab))
}

func TestSync_nativeStaleBaseVer409(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()

	rr, first := nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"v1 [[a]]","encrypted_html":"`+b64("r1")+`","base_ver":""}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	note, err := deps.Store.GetNote(ctx, "r1", "n.md")
	require.NoError(t, err)
	before, err := deps.Store.GetSnapshot(ctx, note.ID)
	require.NoError(t, err)

	stale := `{"versioned":true,` +
		`"files":[{"path":"n.md","md_content":"v2 [[b]]","encrypted_html":"` + b64("r2") + `","base_ver":"0000000000000000000000000000000000000000"},` +
		`{"path":"fresh.md","md_content":"new","encrypted_html":"` + b64("rf") + `","base_ver":""}],` +
		`"assets":[{"path":"img.png","content":"` + b64("png") + `","base_ver":""}]}`
	rr, resp := nativeSync(t, deps, stale)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, "conflict", resp.Error)
	require.Equal(t, []string{"n.md"}, resp.Paths)

	// head unchanged
	require.Equal(t, first.Seq, nativeHead(t, deps).Seq)
	got, _ := nativeHeadContent(t, deps, "n.md")
	require.Equal(t, "v1 [[a]]", got)

	// note row / snapshot / render / asset untouched
	after, err := deps.Store.GetSnapshot(ctx, note.ID)
	require.NoError(t, err)
	require.Equal(t, before.MetadataJSON, after.MetadataJSON)
	require.Equal(t, before.Seq, after.Seq)
	fresh, err := deps.Store.GetNote(ctx, "r1", "fresh.md")
	require.NoError(t, err)
	require.Nil(t, fresh)
	rstore, err := deps.Resolver.RenderStoreFor(ctx, "r1")
	require.NoError(t, err)
	rb, err := rstore.Read("r1", "n.md")
	require.NoError(t, err)
	require.Equal(t, "r1", string(rb))
	rb, err = rstore.Read("r1", "fresh.md") // missing → nil, nil
	require.NoError(t, err)
	require.Empty(t, rb)
	astore, err := deps.Resolver.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	ab, err := astore.Read("r1", "img.png")
	require.True(t, err != nil || len(ab) == 0, "asset must not be written on conflict")
}

// Old plugins send neither "versioned" nor base_ver; for one release they are
// accepted without the per-file check (spec §5.2).
func TestSync_legacyClientWithoutBaseVerAccepted(t *testing.T) {
	deps := newNativeDeps(t)
	rr, first := nativeSync(t, deps, `{"files":[{"path":"n.md","md_content":"v1"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr, second := nativeSync(t, deps, `{"files":[{"path":"n.md","md_content":"v2"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, first.Seq+1, second.Seq)
	got, _ := nativeHeadContent(t, deps, "n.md")
	require.Equal(t, "v2", got)
}

func TestSync_nativeSkipsDiskGate(t *testing.T) {
	deps := newNativeDeps(t)
	require.Nil(t, deps.Cache)
	require.NoError(t, deps.Store.UpsertHealth(context.Background(), 1.0, 100, "crit", nil))
	rr, resp := nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"x","base_ver":""}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, int64(1), resp.Seq)
}

func TestSync_returns503WhileMigrating(t *testing.T) {
	// native repo
	deps := newNativeDeps(t)
	require.True(t, api.MigratingRepos.Acquire("r1", 0))
	rr, resp := nativeSync(t, deps, `{"files":[{"path":"n.md","md_content":"x"}]}`)
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	require.Equal(t, "repo is migrating", resp.Error)
	require.Equal(t, int64(0), nativeHead(t, deps).Seq)
	api.MigratingRepos.Release("r1")
	rr, _ = nativeSync(t, deps, `{"files":[{"path":"n.md","md_content":"x"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// git repo (the import locks a repo that is still on git)
	gdeps := newTestDepsWithCache(t)
	ctx := context.Background()
	gdeps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	gdeps.Store.CreateRepo(ctx, "g1", "G", "https://x.invalid/r.git", "", "main")
	gdeps.Store.GrantAccess(ctx, "a1", "g1", "user", "u1", "editor")
	require.True(t, api.MigratingRepos.Acquire("g1", 0))
	defer api.MigratingRepos.Release("g1")
	req := httptest.NewRequest("POST", "/api/repos/g1/sync", strings.NewReader(`{"files":[]}`))
	req.Header.Set("Authorization", bearerHeader(t, gdeps, "u1", "alice@x.com", false))
	grr := httptest.NewRecorder()
	api.BuildRouter(gdeps).ServeHTTP(grr, req)
	require.Equal(t, http.StatusServiceUnavailable, grr.Code, grr.Body.String())
	require.Contains(t, grr.Body.String(), "repo is migrating")
}

// With versioned=true an empty base_ver means "new file": accepted when the
// path is absent, a conflict once someone else has created it.
func TestSync_nativeNewFileWithEmptyBaseVerWhenVersioned(t *testing.T) {
	deps := newNativeDeps(t)
	rr, _ := nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"mine","base_ver":""}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr, resp := nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"theirs","base_ver":""}]}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, []string{"n.md"}, resp.Paths)
	got, _ := nativeHeadContent(t, deps, "n.md")
	require.Equal(t, "mine", got)

	// versioned with the right base_ver succeeds
	ver := contentstore.GitBlobSHA([]byte("mine"))
	rr, _ = nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"theirs","base_ver":"`+ver+`"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	got, _ = nativeHeadContent(t, deps, "n.md")
	require.Equal(t, "theirs", got)
}

func TestSync_deletedPathsBothForms(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	rr, _ := nativeSync(t, deps, `{"files":[{"path":"a.md","md_content":"A"},{"path":"b.md","md_content":"B"},{"path":"c.md","md_content":"C"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// legacy string form
	rr, _ = nativeSync(t, deps, `{"deleted_paths":["a.md"]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	_, ok := nativeHeadContent(t, deps, "a.md")
	require.False(t, ok)
	n, err := deps.Store.GetNote(ctx, "r1", "a.md")
	require.NoError(t, err)
	require.Nil(t, n)

	// object form, stale base_ver: conflict, nothing deleted
	rr, resp := nativeSync(t, deps, `{"versioned":true,"deleted_paths":[{"path":"b.md","base_ver":"0000000000000000000000000000000000000000"}]}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, []string{"b.md"}, resp.Paths)
	_, ok = nativeHeadContent(t, deps, "b.md")
	require.True(t, ok)
	n, err = deps.Store.GetNote(ctx, "r1", "b.md")
	require.NoError(t, err)
	require.NotNil(t, n)

	// object form, current base_ver; mixed with a legacy string entry
	ver := contentstore.GitBlobSHA([]byte("B"))
	rr, _ = nativeSync(t, deps, `{"versioned":true,"deleted_paths":[{"path":"b.md","base_ver":"`+ver+`"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	_, ok = nativeHeadContent(t, deps, "b.md")
	require.False(t, ok)
	rr, _ = nativeSync(t, deps, `{"deleted_paths":["c.md",{"path":"zzz.md"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	_, ok = nativeHeadContent(t, deps, "c.md")
	require.False(t, ok)

	// object form is validated like the legacy one
	rr, _ = nativeSync(t, deps, `{"deleted_paths":[{"path":"../x.md"}]}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	rr = nativeReq(t, deps, "u2", "POST", "/api/repos/r1/sync", `{"deleted_paths":[42]}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
}

func TestSync_nativeNoopCreatesNoNewSeq(t *testing.T) {
	deps := newNativeDeps(t)
	body := `{"versioned":true,"files":[{"path":"n.md","md_content":"same","base_ver":""}],"data_files":[{"path":"t.csv","content":"a"}]}`
	rr, first := nativeSync(t, deps, body)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	// identical content with an empty base_ver is a no-op, not a conflict
	rr, second := nativeSync(t, deps, body)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, first.Seq, second.Seq)
	require.Equal(t, first.CommitSHA, second.CommitSHA)
	require.Equal(t, first.Seq, nativeHead(t, deps).Seq)
}

// A request that conflicts on one path must leave no trace of any of its
// other items: not in the content store, not in note rows, renders or assets,
// and its deletions must not run.
func TestSync_nativeConflictLeavesNoPartialWrites(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	rr, first := nativeSync(t, deps, `{"files":[{"path":"keep.md","md_content":"K","encrypted_html":"`+b64("rk")+`"},{"path":"hot.md","md_content":"H1"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	keepVer := contentstore.GitBlobSHA([]byte("K"))
	body := `{"versioned":true,` +
		`"files":[{"path":"hot.md","md_content":"H2","base_ver":"stale"},` +
		`{"path":"new.md","md_content":"N","encrypted_html":"` + b64("rn") + `","base_ver":""}],` +
		`"assets":[{"path":"a.png","content":"` + b64("png") + `","base_ver":""}],` +
		`"data_files":[{"path":"d.csv","content":"x","base_ver":""}],` +
		`"deleted_paths":[{"path":"keep.md","base_ver":"` + keepVer + `"}]}`
	rr, resp := nativeSync(t, deps, body)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, []string{"hot.md"}, resp.Paths)

	m := nativeHead(t, deps)
	require.Equal(t, first.Seq, m.Seq)
	for _, p := range []string{"new.md", "a.png", "d.csv"} {
		_, ok := m.Find(p)
		require.False(t, ok, p)
	}
	_, ok := m.Find("keep.md")
	require.True(t, ok)

	n, err := deps.Store.GetNote(ctx, "r1", "keep.md")
	require.NoError(t, err)
	require.NotNil(t, n, "deletion must not run on conflict")
	n, err = deps.Store.GetNote(ctx, "r1", "new.md")
	require.NoError(t, err)
	require.Nil(t, n)
	rstore, err := deps.Resolver.RenderStoreFor(ctx, "r1")
	require.NoError(t, err)
	rb, err := rstore.Read("r1", "keep.md")
	require.NoError(t, err)
	require.Equal(t, "rk", string(rb))
	rb, err = rstore.Read("r1", "new.md") // missing → nil, nil
	require.NoError(t, err)
	require.Empty(t, rb)
	astore, err := deps.Resolver.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	ab, err := astore.Read("r1", "a.png")
	require.True(t, err != nil || len(ab) == 0, "asset must not be written on conflict")
}

// Assets are never pulled, so the plugin cannot know their ver: in native
// mode they are last-writer-wins even in a versioned request, while notes in
// the same request keep the base_ver check.
func TestSync_nativeAssetsAreLastWriterWins(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	asset := func(content string) string {
		return `"assets":[{"path":"_pubobs/obsidian.css","content":"` + b64(content) + `","base_ver":""}]`
	}

	rr, first := nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"N","base_ver":""}],`+asset("css1")+`}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr, second := nativeSync(t, deps, `{"versioned":true,`+asset("css2")+`}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, first.Seq+1, second.Seq)
	// a bogus asset base_ver is ignored too
	rr, third := nativeSync(t, deps, `{"versioned":true,"assets":[{"path":"_pubobs/obsidian.css","content":"`+b64("css3")+`","base_ver":"stale"}]}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, second.Seq+1, third.Seq)
	got, _ := nativeHeadContent(t, deps, "_pubobs/obsidian.css")
	require.Equal(t, "css3", got)

	// a stale note in the same request still conflicts, and the asset is not written
	rr, resp := nativeSync(t, deps, `{"versioned":true,"files":[{"path":"n.md","md_content":"N2","base_ver":"stale"}],`+asset("css4")+`}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, []string{"n.md"}, resp.Paths)
	require.Equal(t, third.Seq, nativeHead(t, deps).Seq)
	got, _ = nativeHeadContent(t, deps, "_pubobs/obsidian.css")
	require.Equal(t, "css3", got)
	astore, err := deps.Resolver.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	ab, err := astore.Read("r1", "_pubobs/obsidian.css")
	require.NoError(t, err)
	require.Equal(t, "css3", string(ab))
}
