package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

// newNativeDeps builds deps with a native repo "r1" (no Cache, as in a
// native-only deployment) and users u1 (reader) and u2 (editor).
func newNativeDeps(t *testing.T) *api.Deps {
	t.Helper()
	deps := newTestDeps(t)
	deps.Resolver = newTestResolver(t, deps)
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
	_, err := deps.Store.CreateRepo(ctx, "r1", "R", "", "", "main")
	require.NoError(t, err)
	require.NoError(t, deps.Store.SetContentBackend(ctx, "r1", "native"))
	deps.Store.GrantAccess(ctx, "a1", "r1", "user", "u1", "reader")
	deps.Store.GrantAccess(ctx, "a2", "r1", "user", "u2", "editor")
	return deps
}

func nativeCommit(t *testing.T, deps *api.Deps, changes ...contentstore.Change) int64 {
	t.Helper()
	cs, err := deps.Content(context.Background(), "r1")
	require.NoError(t, err)
	seq, err := cs.Commit(context.Background(), "r1", changes, "u2", "msg", false)
	require.NoError(t, err)
	return seq
}

func nativeReq(t *testing.T, deps *api.Deps, user, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", bearerHeader(t, deps, user, user+"@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	return rr
}

func TestListFiles_nativeServesHeadManifest(t *testing.T) {
	deps := newNativeDeps(t)
	require.Nil(t, deps.Cache)
	nativeCommit(t, deps,
		contentstore.Change{Path: "hello.md", Content: []byte("# Hi")},
		contentstore.Change{Path: "sub/n.md", Content: []byte("n")},
		contentstore.Change{Path: "t.csv", Content: []byte("a,b")})

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/files", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var files []map[string]string
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&files))
	require.Len(t, files, 2)
	require.Equal(t, "hello.md", files[0]["path"])
	require.Equal(t, "# Hi", files[0]["content"])
	require.NotEmpty(t, files[0]["sha"])
	require.Equal(t, "sub/n.md", files[1]["path"])

	// empty repo serializes as [], not null
	deps2 := newNativeDeps(t)
	rr = nativeReq(t, deps2, "u1", "GET", "/api/repos/r1/files", "")
	require.Equal(t, http.StatusOK, rr.Code)
	require.JSONEq(t, "[]", rr.Body.String())
}

func TestListDataFiles_nativeHonorsExtAndMaxBytes(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps,
		contentstore.Change{Path: "n.md", Content: []byte("# n")},
		contentstore.Change{Path: "_pubobs/x.csv", Content: []byte("meta")},
		contentstore.Change{Path: "small.csv", Content: []byte("a,b\n1,2\n")},
		contentstore.Change{Path: "UP.CSV", Content: []byte("u")},
		contentstore.Change{Path: "big.csv", Content: []byte(strings.Repeat("x", 100))},
		contentstore.Change{Path: "bin.csv", Content: []byte{0xff, 0xfe, 0x00}},
		contentstore.Change{Path: "other.txt", Content: []byte("no")})

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/data-files?ext=.CSV&max_bytes=50", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp struct {
		Files []struct {
			Path, Content, SHA string
			Size               int64
		} `json:"files"`
		Skipped []struct {
			Path   string `json:"path"`
			Size   int64  `json:"size"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	var paths []string
	for _, f := range resp.Files {
		paths = append(paths, f.Path)
		require.NotEmpty(t, f.SHA)
	}
	require.ElementsMatch(t, []string{"small.csv", "UP.CSV"}, paths)
	require.Len(t, resp.Skipped, 2)
	reasons := map[string]string{}
	for _, s := range resp.Skipped {
		reasons[s.Path] = s.Reason
	}
	require.Equal(t, map[string]string{"big.csv": "too_large", "bin.csv": "not_utf8"}, reasons)

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/data-files?ext=zzz", "")
	require.Equal(t, http.StatusOK, rr.Code)
	require.JSONEq(t, `{"files":[],"skipped":[]}`, rr.Body.String())

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/data-files?ext=md", "")
	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestSnapshots_listAndRead(t *testing.T) {
	deps := newNativeDeps(t)
	s1 := nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("one")})
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("two")})

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var list []struct {
		Seq       int64  `json:"seq"`
		Parent    int64  `json:"parent"`
		Author    string `json:"author"`
		Message   string `json:"message"`
		FileCount int    `json:"file_count"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&list))
	require.Len(t, list, 2)
	require.Equal(t, int64(2), list[0].Seq)
	require.Equal(t, int64(1), list[0].Parent)
	require.Equal(t, "u2", list[0].Author)
	require.Equal(t, 1, list[0].FileCount)

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots?before=2&limit=1", "")
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&list))
	require.Len(t, list, 1)
	require.Equal(t, s1, list[0].Seq)

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots/1/files/a.md", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, "one", rr.Body.String())

	require.Equal(t, http.StatusNotFound, nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots/1/files/zzz.md", "").Code)
	require.Equal(t, http.StatusNotFound, nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots/9/files/a.md", "").Code)
	require.Equal(t, http.StatusBadRequest, nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots/x/files/a.md", "").Code)
}

func TestRestore_requiresEditor(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("one")}, contentstore.Change{Path: "b.md", Content: []byte("b1")})
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("two")}, contentstore.Change{Path: "b.md", Content: []byte("b2")})

	rr := nativeReq(t, deps, "u1", "POST", "/api/repos/r1/restore", `{"seq":1}`)
	require.Equal(t, http.StatusForbidden, rr.Code)

	rr = nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":1,"path":"a.md"}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.JSONEq(t, `{"seq":3}`, rr.Body.String())
	cs, _ := deps.Content(context.Background(), "r1")
	a, _, _ := cs.ReadFile(context.Background(), "r1", 0, "a.md")
	b, _, _ := cs.ReadFile(context.Background(), "r1", 0, "b.md")
	require.Equal(t, "one", string(a))
	require.Equal(t, "b2", string(b))

	rr = nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":1}`)
	require.JSONEq(t, `{"seq":4}`, rr.Body.String())

	require.Equal(t, http.StatusNotFound, nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":99}`).Code)
	require.Equal(t, http.StatusNotFound, nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":1,"path":"nope.md"}`).Code)
	require.Equal(t, http.StatusBadRequest, nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":0}`).Code)
	require.Equal(t, http.StatusBadRequest, nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `junk`).Code)
}

func TestExportZip_containsAllHeadFiles(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps,
		contentstore.Change{Path: "a.md", Content: []byte("one")},
		contentstore.Change{Path: "d/t.csv", Content: []byte("x,y")})
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("two")})

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/export.zip", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, "application/zip", rr.Header().Get("Content-Type"))
	require.Contains(t, rr.Header().Get("Content-Disposition"), "attachment")
	got := unzip(t, rr.Body.Bytes())
	require.Equal(t, map[string]string{"a.md": "two", "d/t.csv": "x,y"}, got)

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/export.zip?seq=1", "")
	require.Equal(t, "one", unzip(t, rr.Body.Bytes())["a.md"])

	require.Equal(t, http.StatusNotFound, nativeReq(t, deps, "u1", "GET", "/api/repos/r1/export.zip?seq=9", "").Code)
	require.Equal(t, http.StatusBadRequest, nativeReq(t, deps, "u1", "GET", "/api/repos/r1/export.zip?seq=x", "").Code)
	// no role at all
	deps.Store.UpsertUser(context.Background(), "u3", "c@x.com", "C")
	require.Equal(t, http.StatusForbidden, nativeReq(t, deps, "u3", "GET", "/api/repos/r1/export.zip", "").Code)
}

func unzip(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		require.NoError(t, err)
		d, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(d)
	}
	return out
}

func TestSnapshots_gitRepoRejected(t *testing.T) {
	deps := newNativeDeps(t)
	require.NoError(t, deps.Store.SetContentBackend(context.Background(), "r1", "git"))
	require.Equal(t, http.StatusBadRequest, nativeReq(t, deps, "u1", "GET", "/api/repos/r1/snapshots", "").Code)
}
