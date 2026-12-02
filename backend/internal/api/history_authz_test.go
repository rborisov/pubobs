package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

// An editor of repo A (r1) cannot reach repo B's (r2) history through any
// history endpoint, nor through A's endpoints by naming B's seqs.
func TestHistoryAPI_crossRepoIsolation(t *testing.T) {
	deps := newNativeDeps(t) // u2 is editor of r1 only
	ctx := context.Background()
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("r1-a")})

	_, err := deps.Store.CreateRepoWithBackend(ctx, "r2", "B", "", "", "main", "native")
	require.NoError(t, err)
	cs2, err := deps.Content(ctx, "r2")
	require.NoError(t, err)
	for _, c := range []string{"b1", "b2", "b3"} {
		_, err = cs2.Commit(ctx, "r2", []contentstore.Change{{Path: "secret.md", Content: []byte(c)}}, "x", "m", false)
		require.NoError(t, err)
	}

	denied := func(code int) bool { return code == http.StatusForbidden || code == http.StatusNotFound }
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/repos/r2/snapshots", ""},
		{"GET", "/api/repos/r2/snapshots/1/files/secret.md", ""},
		{"POST", "/api/repos/r2/restore", `{"seq":1}`},
		{"POST", "/api/repos/r2/restore", `{"seq":1,"path":"secret.md"}`},
		{"GET", "/api/repos/r2/export.zip", ""},
	} {
		rr := nativeReq(t, deps, "u2", c.method, c.path, c.body)
		require.True(t, denied(rr.Code), "%s %s: %d %s", c.method, c.path, rr.Code, rr.Body.String())
		require.NotContains(t, rr.Body.String(), "b1")
	}

	// r2's seqs (2, 3) do not exist in r1: A's endpoints answer 404 and
	// never read B's content.
	rr := nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":3}`)
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	rr = nativeReq(t, deps, "u2", "POST", "/api/repos/r1/restore", `{"seq":3,"path":"secret.md"}`)
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	rr = nativeReq(t, deps, "u2", "GET", "/api/repos/r1/snapshots/3/files/secret.md", "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	// Seq 1 exists in both: r1's path namespace never resolves r2's files.
	rr = nativeReq(t, deps, "u2", "GET", "/api/repos/r1/snapshots/1/files/secret.md", "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// Nothing changed in either repo.
	h, err := deps.Store.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(1), h)
	h, err = deps.Store.SnapshotHead(ctx, "r2")
	require.NoError(t, err)
	require.Equal(t, int64(3), h)
}
