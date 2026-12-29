package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

type versionRow struct {
	Seq        int64  `json:"seq"`
	Kind       string `json:"kind"`
	AuthorName string `json:"author_name"`
	Message    string `json:"message"`
	CreatedAt  string `json:"created_at"`
}

func history(t *testing.T, deps *api.Deps, path, extra string) []string {
	t.Helper()
	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/history?path="+url.QueryEscape(path)+extra, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var rows []versionRow
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&rows))
	require.NotNil(t, rows)
	out := []string{}
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%d %s", r.Seq, r.Kind))
	}
	return out
}

func write(path, content string) contentstore.Change {
	return contentstore.Change{Path: path, Content: []byte(content)}
}

func TestHistory_perFileNewestFirstAndPaged(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps, write("a.md", "1"))
	nativeCommit(t, deps, write("b.md", "1"))
	nativeCommit(t, deps, write("a.md", "2"))

	require.Equal(t, []string{"3 modified", "1 added"}, history(t, deps, "a.md", ""))
	require.Equal(t, []string{"3 modified"}, history(t, deps, "a.md", "&limit=1"))
	require.Equal(t, []string{"1 added"}, history(t, deps, "a.md", "&limit=1&before=3"))
	require.Equal(t, []string{}, history(t, deps, "nope.md", ""))

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/history?path=a.md", "")
	var rows []versionRow
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&rows))
	user, err := deps.Store.GetUserByID(context.Background(), "u2")
	require.NoError(t, err)
	want := user.Name
	if want == "" {
		want = user.Email
	}
	require.Equal(t, want, rows[0].AuthorName)
	require.Equal(t, "msg", rows[0].Message)
	require.NotEmpty(t, rows[0].CreatedAt)
}

func TestHistory_limitCappedAt200(t *testing.T) {
	deps := newNativeDeps(t)
	for i := 0; i < 205; i++ {
		nativeCommit(t, deps, write("a.md", fmt.Sprint(i)))
	}
	require.Len(t, history(t, deps, "a.md", "&limit=500"), 200)
	require.Len(t, history(t, deps, "a.md", ""), 50)
}

func TestHistory_awkwardPathAndRename(t *testing.T) {
	deps := newNativeDeps(t)
	old := "Папка/a b #&.md"
	nativeCommit(t, deps, write(old, "same"))
	nativeCommit(t, deps, contentstore.Change{Path: old, Delete: true}, write("new.md", "same"))

	require.Equal(t, []string{"2 deleted", "1 added"}, history(t, deps, old, ""))
	require.Equal(t, []string{"2 added"}, history(t, deps, "new.md", ""))
}

func TestHistory_refusals(t *testing.T) {
	deps := newNativeDeps(t)
	code := func(user, path string) int {
		return nativeReq(t, deps, user, "GET", path, "").Code
	}
	require.Equal(t, http.StatusBadRequest, code("u1", "/api/repos/r1/history"))
	require.Equal(t, http.StatusBadRequest, code("u1", "/api/repos/r1/history?path=a.md&limit=0"))
	require.Equal(t, http.StatusBadRequest, code("u1", "/api/repos/r1/history?path=a.md&before=x"))
	require.Equal(t, http.StatusForbidden, code("stranger", "/api/repos/r1/history?path=a.md"))
	require.NoError(t, deps.Store.SetContentBackend(context.Background(), "r1", "git"))
	require.Equal(t, http.StatusBadRequest, code("u1", "/api/repos/r1/history?path=a.md"))
}

func TestHistoryRebuild(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps, write("a.md", "1"))
	nativeCommit(t, deps, write("a.md", "2"))
	require.NoError(t, deps.Store.DeleteRepoSnapshots(context.Background(), "r1"))

	require.Equal(t, http.StatusForbidden, nativeReq(t, deps, "u1", "POST", "/api/repos/r1/history/rebuild", "").Code)
	rr := nativeReq(t, deps, "u2", "POST", "/api/repos/r1/history/rebuild", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.JSONEq(t, `{"read":2,"restored":2}`, rr.Body.String())
	require.Equal(t, []string{"2 modified", "1 added"}, history(t, deps, "a.md", ""))

	require.NoError(t, deps.Store.SetContentBackend(context.Background(), "r1", "git"))
	require.Equal(t, http.StatusBadRequest, nativeReq(t, deps, "u2", "POST", "/api/repos/r1/history/rebuild", "").Code)
}

// The plugin escapes each segment with encodeURIComponent.
func TestSnapshotFile_namesWithReservedCharacters(t *testing.T) {
	deps := newNativeDeps(t)
	names := map[string]string{
		"a&b.md":          "a%26b.md",
		"a (1).md":        "a%20(1).md",
		"a+b=c@d,e.md":    "a%2Bb%3Dc%40d%2Ce.md",
		"100%.md":         "100%25.md",
		"x%20y.md":        "x%2520y.md",
		"Папка/a b #?.md": "%D0%9F%D0%B0%D0%BF%D0%BA%D0%B0/a%20b%20%23%3F.md",
	}
	for name := range names {
		nativeCommit(t, deps, write(name, name))
	}
	for name, encoded := range names {
		rr := nativeReq(t, deps, "u1", "GET", fmt.Sprintf("/api/repos/r1/snapshots/%d/files/%s", len(names), encoded), "")
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
		require.Equal(t, name, rr.Body.String())
	}
}
