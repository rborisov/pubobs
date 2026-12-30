package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// The plugin and web reader escape each path segment with encodeURIComponent,
// so a "&" in a folder name arrives as %26.
func TestNoteRoutes_decodeEscapedPaths(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps, write("R&D/x.md", "1"))
	const u = "/api/repos/r1/notes/R%26D/x.md"

	rr := nativeReq(t, deps, "u2", "POST", u+"/key", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	notes, err := deps.Store.ListNotes(context.Background(), "r1")
	require.NoError(t, err)
	for _, n := range notes {
		require.Equal(t, "R&D/x.md", n.Path)
	}

	require.Len(t, notes, 1)
	require.NoError(t, deps.Store.UpsertSnapshot(context.Background(), notes[0].ID, "<p/>", "{}", "u2", "1"))
	rr = nativeReq(t, deps, "u2", "GET", "/pub/r1/notes/R%26D/x.md", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), `"path":"R\u0026D/x.md"`)
}

// Decoding must not let an escaped "../" reach the stores.
func TestNoteRoutes_refuseEscapedTraversal(t *testing.T) {
	deps := newNativeDeps(t)
	nativeCommit(t, deps, write("a.md", "1"))
	for _, c := range []struct{ method, url string }{
		{"GET", "/pub/r1/notes/..%2F..%2Fsecret.md"},
		{"GET", "/pub/r1/assets/..%2F..%2Fsecret.png"},
		{"GET", "/pub/r1/render/..%2F..%2Fsecret.md"},
		{"POST", "/api/repos/r1/notes/..%2F..%2Fsecret.md/key"},
	} {
		rr := nativeReq(t, deps, "u2", c.method, c.url, "")
		require.Equal(t, http.StatusNotFound, rr.Code, "%s %s: %s", c.method, c.url, rr.Body.String())
	}
}
