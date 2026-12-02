package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/stretchr/testify/require"
)

// nativeNote commits path to the native repo r1 and registers the note and
// its snapshot; it returns the file's current ver.
func nativeNote(t *testing.T, deps *api.Deps, path, content string) string {
	t.Helper()
	ctx := context.Background()
	seq := nativeCommit(t, deps, contentstore.Change{Path: path, Content: []byte(content)})
	note, err := deps.Store.UpsertNote(ctx, "r1", path)
	require.NoError(t, err)
	require.NoError(t, deps.Store.UpsertSnapshotSeq(ctx, note.ID, "", "{}", "u2", seq))
	cs, err := deps.Content(ctx, "r1")
	require.NoError(t, err)
	head, err := cs.Head(ctx, "r1")
	require.NoError(t, err)
	ref, ok := head.Find(path)
	require.True(t, ok)
	return ref.Ver
}

func headComments(t *testing.T, deps *api.Deps, notePath string) []gitcache.ParsedComment {
	t.Helper()
	cs, err := deps.Content(context.Background(), "r1")
	require.NoError(t, err)
	data, _, err := cs.ReadFile(context.Background(), "r1", 0, gitcache.CommentsFilePath(notePath))
	require.NoError(t, err)
	return gitcache.ParseComments(string(data))
}

func cbody(text, ver string) string {
	b, _ := json.Marshal(map[string]string{"body": text, "note_commit_sha": ver})
	return string(b)
}

func TestAddComment_nativeAppendsSnapshotAsCommenter(t *testing.T) {
	deps := newNativeDeps(t)
	require.Nil(t, deps.Cache)
	nativeNote(t, deps, "n.md", "# n")
	cs, _ := deps.Content(context.Background(), "r1")
	before, _ := cs.Head(context.Background(), "r1")

	rr := nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/n.md/comments", cbody("hello", "v"))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	after, _ := cs.Head(context.Background(), "r1")
	require.Equal(t, before.Seq+1, after.Seq)
	require.Equal(t, "Alice", after.Author)
	rows, err := deps.Store.ListSnapshots(context.Background(), "r1", 1, 0)
	require.NoError(t, err)
	require.Equal(t, "u1", rows[0].AuthorUserID)
	require.Equal(t, "comment on n.md", after.Message)
	cm := headComments(t, deps, "n.md")
	require.Len(t, cm, 1)
	require.Equal(t, "Alice", cm[0].AuthorName)
	require.Equal(t, "hello", cm[0].Body)

	// guest author on the public path
	require.NoError(t, deps.Store.SetRepoAllowGuest(context.Background(), "r1", true))
	req := httptest.NewRequest("POST", "/pub/r1/notes/n.md/comments", strings.NewReader(
		`{"body":"hi from guest","author_name":"Zed","note_commit_sha":"v"}`))
	g := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(g, req)
	require.Equal(t, http.StatusCreated, g.Code, g.Body.String())
	head, _ := cs.Head(context.Background(), "r1")
	require.Equal(t, "Zed", head.Author)
	rows, err = deps.Store.ListSnapshots(context.Background(), "r1", 1, 0)
	require.NoError(t, err)
	require.Equal(t, "guest:Zed", rows[0].AuthorUserID)
	require.Len(t, headComments(t, deps, "n.md"), 2)
}

func TestAddComment_nativeConcurrentAllLand(t *testing.T) {
	deps := newNativeDeps(t)
	nativeNote(t, deps, "n.md", "# n")
	const n = 20
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rr := nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/n.md/comments", cbody(fmt.Sprintf("c%d", i), "v"))
			codes[i] = rr.Code
		}(i)
	}
	wg.Wait()
	for _, c := range codes {
		require.Equal(t, http.StatusCreated, c)
	}
	require.Len(t, headComments(t, deps, "n.md"), n)
}

func TestListComments_nativeReadsHeadFile(t *testing.T) {
	deps := newNativeDeps(t)
	nativeNote(t, deps, "n.md", "# n")

	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/notes/n.md/comments", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.JSONEq(t, "[]", rr.Body.String())

	require.Equal(t, http.StatusCreated, nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/n.md/comments", cbody("one", "")).Code)
	rr = nativeReq(t, deps, "u2", "GET", "/api/repos/r1/notes/n.md/comments", "")
	require.Equal(t, http.StatusOK, rr.Code)
	var out []map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&out))
	require.Len(t, out, 1)
	require.Equal(t, "one", out[0]["body"])
	require.Equal(t, "Alice", out[0]["author_name"])
}

func TestPubComments_nativeGuestPostAndList(t *testing.T) {
	deps := newNativeDeps(t)
	nativeNote(t, deps, "n.md", "# n")
	require.NoError(t, deps.Store.SetRepoAllowGuest(context.Background(), "r1", true))

	req := httptest.NewRequest("POST", "/pub/r1/notes/n.md/comments", strings.NewReader(`{"body":"public hi","author_name":"Zed"}`))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	rr = httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, httptest.NewRequest("GET", "/pub/r1/notes/n.md/comments", nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out []map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&out))
	require.Len(t, out, 1)
	require.Equal(t, "public hi", out[0]["body"])
	require.Equal(t, "Zed", out[0]["author_name"])
}

func TestComments_nativeOutdatedWhenNoteChanges(t *testing.T) {
	deps := newNativeDeps(t)
	v1 := nativeNote(t, deps, "n.md", "# v1")

	// the note view exposes the native ver as git_commit_sha
	rr := nativeReq(t, deps, "u1", "GET", "/api/repos/r1/notes/n.md", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var view map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&view))
	require.Equal(t, v1, view["git_commit_sha"])

	require.Equal(t, http.StatusCreated, nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/n.md/comments", cbody("old", v1)).Code)
	v2 := nativeNote(t, deps, "n.md", "# v2")
	require.NotEqual(t, v1, v2)
	require.Equal(t, http.StatusCreated, nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/n.md/comments", cbody("new", v2)).Code)

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/notes/n.md/comments", "")
	var out []map[string]any
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&out))
	require.Len(t, out, 2)
	require.Equal(t, true, out[0]["is_outdated"])
	require.Equal(t, false, out[1]["is_outdated"])
}

func TestListNotes_nativeNilCacheCommentCounts(t *testing.T) {
	deps := newNativeDeps(t)
	require.Nil(t, deps.Cache)
	nativeNote(t, deps, "a.md", "# a")
	nativeNote(t, deps, "b.md", "# b")
	require.NoError(t, deps.Store.SetRepoAllowGuest(context.Background(), "r1", true))
	for i := 0; i < 2; i++ {
		require.Equal(t, http.StatusCreated, nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/a.md/comments", cbody("c", "")).Code)
	}

	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, httptest.NewRequest("GET", "/pub/r1", nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp struct {
		Notes []struct {
			Path         string `json:"path"`
			CommentCount int    `json:"comment_count"`
		} `json:"notes"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&resp))
	counts := map[string]int{}
	for _, n := range resp.Notes {
		counts[n.Path] = n.CommentCount
	}
	require.Equal(t, map[string]int{"a.md": 2, "b.md": 0}, counts)

	rr = nativeReq(t, deps, "u1", "GET", "/api/repos/r1/notes", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

func TestAdminStorageUsage_nilCache(t *testing.T) {
	deps := newNativeDeps(t)
	req := httptest.NewRequest("GET", "/api/admin/storage-usage", nil)
	req.Header.Set("Authorization", bearerHeader(t, deps, "u1", "alice@x.com", true))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.NotEqual(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
}

func TestAddComment_nativeRejectsNonNotePaths(t *testing.T) {
	deps := newNativeDeps(t)
	nativeNote(t, deps, "n.md", "# n")
	cs, _ := deps.Content(context.Background(), "r1")
	before, _ := cs.Head(context.Background(), "r1")
	// a note row with a non-note path must be refused too
	_, err := deps.Store.UpsertNote(context.Background(), "r1", "_pubobs/x.md")
	require.NoError(t, err)
	for _, p := range []string{"../x.md", "a/../../b.md", "a%0Ab.md", "_pubobs/x.md", "ghost.md", "n-comments.md"} {
		rr := nativeReq(t, deps, "u1", "POST", "/api/repos/r1/notes/"+p+"/comments", cbody("evil", ""))
		require.GreaterOrEqual(t, rr.Code, 400, p)
		require.Less(t, rr.Code, 500, p)
	}
	after, _ := cs.Head(context.Background(), "r1")
	require.Equal(t, before.Seq, after.Seq)
	require.Len(t, after.Files, 1)
}

func TestCommentStripe_sameKeySameStripe(t *testing.T) {
	require.Same(t, api.CommentStripe("r1", "a-comments.md"), api.CommentStripe("r1", "a-comments.md"))
	seen := map[any]bool{}
	for i := 0; i < 1000; i++ {
		seen[api.CommentStripe("r1", fmt.Sprintf("p%d-comments.md", i))] = true
	}
	require.LessOrEqual(t, len(seen), 64)
}

func TestPubComment_nativeAuthenticatedUserWithoutEmailKeepsID(t *testing.T) {
	deps := newNativeDeps(t)
	nativeNote(t, deps, "n.md", "# n")
	require.NoError(t, deps.Store.SetRepoAllowGuest(context.Background(), "r1", true))
	deps.Store.UpsertUser(context.Background(), "u3", "", "NoMail")
	req := httptest.NewRequest("POST", "/pub/r1/notes/n.md/comments", strings.NewReader(`{"body":"hi"}`))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u3", "", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rows, err := deps.Store.ListSnapshots(context.Background(), "r1", 1, 0)
	require.NoError(t, err)
	require.Equal(t, "u3", rows[0].AuthorUserID)
}
