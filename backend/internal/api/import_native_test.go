package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

// gitIn runs git in dir with a fixed identity and returns trimmed stdout.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false", "-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@x.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@x.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// newImportBare creates an empty bare repo whose default branch is main.
func newImportBare(t *testing.T) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote.git")
	gitIn(t, "", "init", "--bare", "--initial-branch=main", bare)
	return bare
}

// pushToBare clones bare (main), lets edit change the work tree, then commits
// everything and pushes to main. Returns the new main sha.
func pushToBare(t *testing.T, bare string, edit func(work string)) string {
	t.Helper()
	work := t.TempDir()
	if gitIn(t, bare, "for-each-ref", "refs/heads/main") == "" {
		gitIn(t, work, "init", "--initial-branch=main", ".")
		gitIn(t, work, "remote", "add", "origin", bare)
	} else {
		gitIn(t, work, "clone", "--branch", "main", bare, ".")
	}
	edit(work)
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-m", "change")
	gitIn(t, work, "push", "origin", "HEAD:main")
	return gitIn(t, bare, "rev-parse", "main")
}

func writeFiles(t *testing.T, work string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(work, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte(c), 0644))
	}
}

func gitHashObject(t *testing.T, content string) string {
	t.Helper()
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

// newImportDeps returns deps with a git cache and a native content store. u1
// is the owner of git repo "g1" whose remote is remote.
func newImportDeps(t *testing.T, remote string) *api.Deps {
	t.Helper()
	deps := newTestDepsWithCache(t)
	deps.Content = func(ctx context.Context, repoID string) (*contentstore.Store, error) {
		blobs, err := deps.Resolver.ContentStoreFor(ctx, repoID)
		if err != nil {
			return nil, err
		}
		return contentstore.New(blobs, deps.Store), nil
	}
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u1", "alice@x.com", "Alice")
	deps.Store.UpsertUser(ctx, "u2", "bob@x.com", "Bob")
	_, err := deps.Store.CreateRepo(ctx, "g1", "G", remote, "", "main")
	require.NoError(t, err)
	require.NoError(t, deps.Store.SetRepoOwner(ctx, "g1", "u1"))
	deps.Store.GrantAccess(ctx, "a2", "g1", "user", "u2", "editor")
	return deps
}

func repoBackend(t *testing.T, deps *api.Deps, id string) string {
	t.Helper()
	r, err := deps.Store.GetRepo(context.Background(), id)
	require.NoError(t, err)
	return r.ContentBackend
}

func snapshotHead(t *testing.T, deps *api.Deps, id string) int64 {
	t.Helper()
	h, err := deps.Store.SnapshotHead(context.Background(), id)
	require.NoError(t, err)
	return h
}

func importHead(t *testing.T, deps *api.Deps, id string) *contentstore.Manifest {
	t.Helper()
	cs, err := deps.Content(context.Background(), id)
	require.NoError(t, err)
	m, err := cs.Head(context.Background(), id)
	require.NoError(t, err)
	return m
}

func readHeadFile(t *testing.T, deps *api.Deps, id, path string) []byte {
	t.Helper()
	cs, err := deps.Content(context.Background(), id)
	require.NoError(t, err)
	data, _, err := cs.ReadFile(context.Background(), id, 0, path)
	require.NoError(t, err, path)
	return data
}

var allKinds = map[string]string{
	"notes/a.md":              "# A\n\nhello [[b]]\n",
	"notes/a-comments.md":     "# Comments on [[a]]\n\n- nice\n",
	"assets/img.png":          "\x89PNG\r\n\x1a\n\x00\x01\xff\xfe\xc0\xafnot-utf8\x00",
	"data/table.csv":          "a,b\n1,2\n",
	"deep/nested/dir/x.md":    "x",
	"My Notes/über ñ 日本 a.md": "unicode path",
	"ws.txt":                  "  padded  \n\n",
	"empty.txt":               "",
	"crlf.md":                 "line1\r\nline2\r\n",
}

func TestImport_headOnlyCopiesAllFileKinds(t *testing.T) {
	bare := newImportBare(t)
	headSHA := pushToBare(t, bare, func(w string) { writeFiles(t, w, allKinds) })
	deps := newImportDeps(t, bare)
	ctx := context.Background()
	note, err := deps.Store.UpsertNote(ctx, "g1", "notes/a.md")
	require.NoError(t, err)

	res, err := api.ImportToNative(ctx, deps, "g1", api.ImportOpts{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Snapshots)
	require.Equal(t, len(allKinds), res.Files)
	require.Equal(t, headSHA, res.HeadSHA)

	m := importHead(t, deps, "g1")
	require.Equal(t, int64(1), m.Seq)
	require.Len(t, m.Files, len(allKinds))
	require.Equal(t, "Alice", m.Author)
	rows, err := deps.Store.ListSnapshots(ctx, "g1", 10, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "u1", rows[0].AuthorUserID, "the repo owner authors the import")
	require.Equal(t, "Imported from "+bare, m.Message)
	for p, c := range allKinds {
		require.Equal(t, []byte(c), readHeadFile(t, deps, "g1", p), p)
	}

	// Existing DB rows are untouched.
	again, err := deps.Store.UpsertNote(ctx, "g1", "notes/a.md")
	require.NoError(t, err)
	require.Equal(t, note.ID, again.ID)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
}

func TestImport_verifiesBlobSHAsAndFlips(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, allKinds) })
	deps := newImportDeps(t, bare)

	hookRan := false
	defer api.SetImportAfterCommitHook(func(attempt int) {
		hookRan = true
		require.Equal(t, "git", repoBackend(t, deps, "g1"), "backend must flip only after verification")
	})()

	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.NoError(t, err)
	require.True(t, hookRan)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
	m := importHead(t, deps, "g1")
	require.Len(t, m.Files, len(allKinds))
	for _, f := range m.Files {
		want := gitHashObject(t, allKinds[f.Path])
		require.Equal(t, want, f.Ver, f.Path)
		require.Equal(t, contentstore.GitBlobSHA([]byte(allKinds[f.Path])), f.Ver, f.Path)
	}
}

func TestImport_headMovedDuringCloneReimportsOnce(t *testing.T) {
	t.Run("moved once", func(t *testing.T) {
		bare := newImportBare(t)
		pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "v1", "b.md": "b"}) })
		deps := newImportDeps(t, bare)
		var newHead string
		defer api.SetImportAfterCommitHook(func(attempt int) {
			if attempt == 1 {
				newHead = pushToBare(t, bare, func(w string) {
					writeFiles(t, w, map[string]string{"a.md": "v2", "c.md": "c"})
					require.NoError(t, os.Remove(filepath.Join(w, "b.md")))
				})
			}
		})()

		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
		require.NoError(t, err)
		require.Equal(t, 2, res.Snapshots)
		require.Equal(t, 2, res.Files)
		require.Equal(t, newHead, res.HeadSHA)
		m := importHead(t, deps, "g1")
		require.Equal(t, int64(2), m.Seq)
		require.Len(t, m.Files, 2)
		require.Equal(t, []byte("v2"), readHeadFile(t, deps, "g1", "a.md"))
		require.Equal(t, []byte("c"), readHeadFile(t, deps, "g1", "c.md"))
		_, ok := m.Find("b.md")
		require.False(t, ok, "a file deleted on the remote must not survive the re-import")
		require.Equal(t, "native", repoBackend(t, deps, "g1"))
	})

	t.Run("moved twice fails", func(t *testing.T) {
		bare := newImportBare(t)
		pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "v1"}) })
		deps := newImportDeps(t, bare)
		n := 0
		defer api.SetImportAfterCommitHook(func(attempt int) {
			n++
			pushToBare(t, bare, func(w string) {
				writeFiles(t, w, map[string]string{"a.md": strings.Repeat("v", n+1)})
			})
		})()

		_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "kept moving")
		require.Equal(t, 2, n)
		require.Equal(t, "git", repoBackend(t, deps, "g1"))
		require.Equal(t, int64(0), snapshotHead(t, deps, "g1"), "snapshots of a failed import must be removed")
	})
}

func TestImport_symlinkSubmoduleFailsSafe(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) {
		writeFiles(t, w, map[string]string{"a.md": "a", `bad\name.md`: "x"})
		require.NoError(t, os.Symlink("a.md", filepath.Join(w, "link.md")))
	})
	// A gitlink (submodule entry) pointing at some commit.
	sub := newImportBare(t)
	subSHA := pushToBare(t, sub, func(w string) { writeFiles(t, w, map[string]string{"s.md": "s"}) })
	pushToBare(t, bare, func(w string) {
		// The empty directory keeps `add -A` from staging the gitlink's removal.
		require.NoError(t, os.MkdirAll(filepath.Join(w, "vendor", "sub"), 0755))
		gitIn(t, w, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",vendor/sub")
	})
	deps := newImportDeps(t, bare)

	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.Error(t, err)
	// Paths are quoted (Go syntax) so control characters cannot hide in them.
	for _, p := range []string{"link.md", "vendor/sub", `bad\name.md`} {
		require.Contains(t, err.Error(), strconv.Quote(p))
	}
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
	require.Equal(t, int64(0), snapshotHead(t, deps, "g1"))
}

func TestImport_failureLeavesGitBackend(t *testing.T) {
	const secret = "s3cr3tPW-xyz"
	for name, remote := range map[string]string{
		"unreachable path": filepath.Join(t.TempDir(), "missing.git"),
		"unreachable http": "http://127.0.0.1:1/r.git",
	} {
		t.Run(name, func(t *testing.T) {
			deps := newImportDeps(t, remote)
			enc, err := auth.EncryptCreds(deps.Config.SecretKey, `{"username":"bob","password":"`+secret+`"}`)
			require.NoError(t, err)
			_, err = deps.Store.CreateRepo(context.Background(), "g2", "G2", remote, enc, "main")
			require.NoError(t, err)

			_, err = api.ImportToNative(context.Background(), deps, "g2", api.ImportOpts{Actor: "u1"})
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
			require.Equal(t, "git", repoBackend(t, deps, "g2"))
			require.Equal(t, int64(0), snapshotHead(t, deps, "g2"))
			require.False(t, api.MigratingRepos.IsLocked("g2"), "the lock is released on failure")

			rr := migrateReq(t, deps, "admin", true, "g2", `{}`)
			require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
			require.NotContains(t, rr.Body.String(), secret)
		})
	}
}

func TestImport_blocksSyncWith503(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps := newImportDeps(t, bare)

	syncCode := 0
	var syncBody string
	defer api.SetImportAfterCommitHook(func(int) {
		req := httptest.NewRequest("POST", "/api/repos/g1/sync", strings.NewReader(`{"files":[{"path":"n.md","md_content":"x"}]}`))
		req.Header.Set("Authorization", bearerHeader(t, deps, "u2", "bob@x.com", false))
		rr := httptest.NewRecorder()
		api.BuildRouter(deps).ServeHTTP(rr, req)
		syncCode, syncBody = rr.Code, rr.Body.String()
	})()

	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, syncCode, syncBody)
	require.Contains(t, syncBody, "repo is migrating")
	require.False(t, api.MigratingRepos.IsLocked("g1"))
}

func TestImport_waitsForInflightSync(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps := newImportDeps(t, bare)

	end, ok := api.MigratingRepos.Begin("g1")
	require.True(t, ok)
	done := make(chan error, 1)
	go func() {
		_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
		done <- err
	}()
	require.Eventually(t, func() bool { return api.MigratingRepos.IsLocked("g1") }, 5*time.Second, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("import finished while a sync was in flight: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	require.Equal(t, int64(0), snapshotHead(t, deps, "g1"), "nothing is written before the in-flight sync ends")
	end()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("import did not proceed after the in-flight sync ended")
	}
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
}

func TestImport_lockTimeout(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps := newImportDeps(t, bare)
	defer api.SetImportLockWait(20 * time.Millisecond)()
	end, ok := api.MigratingRepos.Begin("g1")
	require.True(t, ok)
	defer end()

	rr := migrateReq(t, deps, "admin", true, "g1", `{}`)
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
	require.False(t, api.MigratingRepos.IsLocked("g1"))
}

func TestImport_tempCloneRemovedOnAllPaths(t *testing.T) {
	base := t.TempDir()
	defer api.SetImportTempBase(base)()
	requireEmpty := func(when string) {
		t.Helper()
		entries, err := os.ReadDir(base)
		require.NoError(t, err)
		require.Empty(t, entries, when)
	}

	// success
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps := newImportDeps(t, bare)
	sawClone := false
	restore := api.SetImportAfterCommitHook(func(int) {
		entries, _ := os.ReadDir(base)
		sawClone = sawClone || len(entries) > 0
	})
	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	restore()
	require.NoError(t, err)
	require.True(t, sawClone, "the clone must live under the import temp base")
	requireEmpty("after success")

	// clone failure
	deps = newImportDeps(t, filepath.Join(t.TempDir(), "missing.git"))
	_, err = api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.Error(t, err)
	requireEmpty("after clone failure")

	// unsupported entry
	bare = newImportBare(t)
	pushToBare(t, bare, func(w string) { require.NoError(t, os.Symlink("x", filepath.Join(w, "l"))) })
	deps = newImportDeps(t, bare)
	_, err = api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.Error(t, err)
	requireEmpty("after unsupported entry")

	// remote head moved on both attempts (fails after the commits, before the flip)
	bare = newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps = newImportDeps(t, bare)
	n := 0
	restore = api.SetImportAfterCommitHook(func(int) {
		n++
		pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": strings.Repeat("a", n+1)}) })
	})
	_, err = api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	restore()
	require.Error(t, err)
	requireEmpty("after remote-head-moved failure")
}

func TestImport_historyNotImplemented(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps := newImportDeps(t, bare)
	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.ErrorContains(t, err, "history import not implemented yet")
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
}

// migrateReq calls the migrate endpoint as who: "admin" is an instance admin,
// otherwise a user id (userAdmin sets the global user-admin flag).
func migrateReq(t *testing.T, deps *api.Deps, who string, userAdmin bool, repoID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/admin/repos/"+repoID+"/migrate-native", strings.NewReader(body))
	switch {
	case who == "admin":
		req.Header.Set("Authorization", bearerHeader(t, deps, "root", "root@x.com", true))
	case userAdmin:
		req.Header.Set("Authorization", bearerHeaderUserAdmin(t, deps, who, who+"@x.com"))
	default:
		req.Header.Set("Authorization", bearerHeader(t, deps, who, who+"@x.com", false))
	}
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	return rr
}

func TestMigrateNativeEndpoint_roles(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a", "img.png": "\x00\xff"}) })
	deps := newImportDeps(t, bare)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "u3", "u3@x.com", "Reader")
	deps.Store.UpsertUser(ctx, "u4", "u4@x.com", "RepoAdmin")
	deps.Store.GrantAccess(ctx, "a3", "g1", "user", "u3", "reader")
	deps.Store.GrantAccess(ctx, "a4", "g1", "user", "u4", "admin")

	require.Equal(t, http.StatusForbidden, migrateReq(t, deps, "u3", false, "g1", `{}`).Code, "reader")
	require.Equal(t, http.StatusForbidden, migrateReq(t, deps, "u2", false, "g1", `{}`).Code, "editor")
	require.Equal(t, http.StatusForbidden, migrateReq(t, deps, "u2", true, "g1", `{}`).Code, "user admin with only editor role")

	rr := migrateReq(t, deps, "u4", true, "g1", `{"history":true,"max_commits":10}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "history import not available yet")
	require.Equal(t, "git", repoBackend(t, deps, "g1"))

	rr = migrateReq(t, deps, "u4", true, "g1", `{}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp map[string]int
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Equal(t, map[string]int{"snapshots": 1, "files": 2}, resp)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))

	// Now native: a second migration is refused.
	rr = migrateReq(t, deps, "admin", false, "g1", `{}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	require.Equal(t, int64(1), snapshotHead(t, deps, "g1"))

	rr = migrateReq(t, deps, "admin", false, "nope", `{}`)
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}
