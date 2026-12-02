package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/stretchr/testify/require"
)

// Web comment appends write to the repo like a sync does, so they take the
// same in-flight registration against the git→native migration.

func newCommentGateDeps(t *testing.T) (*api.Deps, string) {
	t.Helper()
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"n.md": "# N\n"}) })
	deps := newImportDeps(t, bare)
	_, err := deps.Store.UpsertNote(context.Background(), "g1", "n.md")
	require.NoError(t, err)
	return deps, bare
}

// commentEndpoints are the two git-capable comment writers: the wiki API and
// the public reader.
var commentEndpoints = map[string]string{
	"wiki": "/api/repos/g1/notes/n.md/comments",
	"pub":  "/pub/g1/notes/n.md/comments",
}

func postComment(t *testing.T, deps *api.Deps, url, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", url, strings.NewReader(`{"body":"`+body+`"}`))
	req.Header.Set("Authorization", bearerHeader(t, deps, "u2", "bob@x.com", false))
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, req)
	return rr
}

func TestComment_gitRepo503WhileMigrating(t *testing.T) {
	for name, url := range commentEndpoints {
		t.Run(name, func(t *testing.T) {
			deps, bare := newCommentGateDeps(t)
			before := gitIn(t, bare, "rev-parse", "main")
			require.True(t, api.MigratingRepos.Acquire("g1", 0))
			rr := postComment(t, deps, url, "blocked")
			api.MigratingRepos.Release("g1")
			require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
			require.Contains(t, rr.Body.String(), "repo is migrating")
			require.Equal(t, before, gitIn(t, bare, "rev-parse", "main"), "nothing pushed")

			rr = postComment(t, deps, url, "after")
			require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		})
	}
}

func TestComment_inflightDelaysAcquire(t *testing.T) {
	for name, url := range commentEndpoints {
		t.Run(name, func(t *testing.T) {
			deps, _ := newCommentGateDeps(t)
			entered := make(chan struct{})
			release := make(chan struct{})
			defer api.SetAfterRepoWriteBeginHook(func(string) {
				close(entered)
				<-release
			})()

			done := make(chan int, 1)
			go func() {
				req := httptest.NewRequest("POST", url, strings.NewReader(`{"body":"inflight"}`))
				req.Header.Set("Authorization", bearerHeader(t, deps, "u2", "bob@x.com", false))
				rr := httptest.NewRecorder()
				api.BuildRouter(deps).ServeHTTP(rr, req)
				done <- rr.Code
			}()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("comment never registered in flight")
			}
			require.False(t, api.MigratingRepos.Acquire("g1", 30*time.Millisecond), "Acquire must wait for the in-flight comment")
			require.False(t, api.MigratingRepos.IsLocked("g1"))

			got := make(chan bool, 1)
			go func() { got <- api.MigratingRepos.Acquire("g1", 10*time.Second) }()
			require.Eventually(t, func() bool { return api.MigratingRepos.IsLocked("g1") }, time.Second, time.Millisecond)
			close(release)
			require.Equal(t, http.StatusCreated, <-done)
			require.True(t, <-got, "Acquire succeeds once the comment ends")
			api.MigratingRepos.Release("g1")
		})
	}
}

func TestComment_staleRowRoutesToNativeAfterBegin(t *testing.T) {
	for name, url := range commentEndpoints {
		t.Run(name, func(t *testing.T) {
			deps, bare := newCommentGateDeps(t)
			before := gitIn(t, bare, "rev-parse", "main")
			// The handler loaded the row (git) before Begin; the flip to
			// native completes while it waits.
			defer api.SetAfterRepoWriteBeginHook(func(id string) {
				require.NoError(t, deps.Store.SetContentBackend(context.Background(), id, "native"))
			})()

			rr := postComment(t, deps, url, "routed-native")
			require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
			require.Contains(t, string(readHeadFile(t, deps, "g1", "n-comments.md")), "routed-native")
			require.Equal(t, before, gitIn(t, bare, "rev-parse", "main"), "a stale git row must not push to git after the flip")
		})
	}
}
