package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/stretchr/testify/require"
)

// staleClone gives deps a git cache holding a leftover clone of r1 with the
// given files, as left behind by a repo imported from git.
func staleClone(t *testing.T, deps *api.Deps, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	deps.Cache = gitcache.NewCache(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "r1", ".git"), 0o755))
	for p, c := range files {
		full := filepath.Join(dir, "r1", p)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(c), 0o644))
	}
}

func pubGet(t *testing.T, deps *api.Deps, path string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	api.BuildRouter(deps).ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
	return rr
}

func TestPubGetAsset_nativeReadsContentStoreAndBackfills(t *testing.T) {
	for _, withStaleClone := range []bool{false, true} {
		deps := newNativeDeps(t)
		ctx := context.Background()
		require.NoError(t, deps.Store.SetRepoAllowGuest(ctx, "r1", true))
		if withStaleClone {
			staleClone(t, deps, map[string]string{"img.png": "stale-from-clone"})
		}
		nativeCommit(t, deps, contentstore.Change{Path: "img.png", Content: []byte("fresh-native")})

		rr := pubGet(t, deps, "/pub/r1/assets/img.png")
		require.Equal(t, http.StatusOK, rr.Code, "stale clone=%v: %s", withStaleClone, rr.Body.String())
		require.Equal(t, "fresh-native", rr.Body.String())

		astore, err := deps.Resolver.AssetStoreFor(ctx, "r1")
		require.NoError(t, err)
		got, err := astore.Read("r1", "img.png")
		require.NoError(t, err)
		require.Equal(t, "fresh-native", string(got), "backfilled from the content store")

		rr = pubGet(t, deps, "/pub/r1/assets/missing.png")
		require.Equal(t, http.StatusNotFound, rr.Code)
	}
}

func TestPubGetNote_nativeMissingRenderBlobRendersFromContentStore(t *testing.T) {
	for _, withStaleClone := range []bool{false, true} {
		deps := newNativeDeps(t)
		ctx := context.Background()
		require.NoError(t, deps.Store.SetRepoAllowGuest(ctx, "r1", true))
		if withStaleClone {
			staleClone(t, deps, map[string]string{"n.md": "# STALE", "n.html": "<p>STALE</p>"})
		}
		nativeNote(t, deps, "n.md", "# Fresh native\n")

		rr := pubGet(t, deps, "/pub/r1/notes/n.md")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		html, _ := resp["html_content"].(string)
		require.Contains(t, html, "Fresh native", "stale clone=%v", withStaleClone)
		require.NotContains(t, html, "STALE")
		require.Nil(t, resp["render_pending"])
	}
}

func TestImport_evictsStaleCloneAfterFlip(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "# A"}) })
	deps := newImportDeps(t, bare)
	dir := t.TempDir()
	deps.Cache = gitcache.NewCache(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "g1", ".git"), 0o755))
	require.True(t, deps.Cache.IsCloned("g1"))

	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.NoError(t, err)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
	require.False(t, deps.Cache.IsCloned("g1"), "the stale git clone is evicted after the flip")
}

// A content-store failure on the native note fallback is logged (with the
// repo id), not silently reported as render_pending.
func TestPubGetNote_nativeContentErrorIsLogged(t *testing.T) {
	deps := newNativeDeps(t)
	ctx := context.Background()
	require.NoError(t, deps.Store.SetRepoAllowGuest(ctx, "r1", true))
	nativeNote(t, deps, "n.md", "# hi\n")
	deps.Content = func(context.Context, string) (*contentstore.Store, error) {
		return nil, errors.New("content backend down")
	}
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	rr := pubGet(t, deps, "/pub/r1/notes/n.md")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), `"render_pending":true`)
	require.Contains(t, buf.String(), "r1")
	require.Contains(t, buf.String(), "content backend down")
}
