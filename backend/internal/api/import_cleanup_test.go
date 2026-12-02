package api_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

func importMarker(t *testing.T, deps *api.Deps, id string) *int64 {
	t.Helper()
	m, err := deps.Store.GetImportStartHead(context.Background(), id)
	require.NoError(t, err)
	return m
}

// commitDirect writes a snapshot of path=content to repo id's content store
// (whatever its backend), as a crashed import or an earlier native life would.
func commitDirect(t *testing.T, deps *api.Deps, id, path, content, msg string) {
	t.Helper()
	cs, err := deps.Content(context.Background(), id)
	require.NoError(t, err)
	_, err = cs.Commit(context.Background(), id, []contentstore.Change{{Path: path, Content: []byte(content)}}, "u1", msg, false)
	require.NoError(t, err)
}

func commentsBare(t *testing.T) string {
	t.Helper()
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) {
		writeFiles(t, w, map[string]string{"n.md": "n", "n-comments.md": commentRecord("A", "1111111111111111111111111111111111111111", "a", cmtTS)})
	})
	return bare
}

func TestImport_markerSetDuringImportClearedAfter(t *testing.T) {
	deps := newImportDeps(t, commentsBare(t))
	var during *int64
	defer api.SetImportAfterCommitHook(func(int) { during = importMarker(t, deps, "g1") })()
	_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
	require.NoError(t, err)
	require.NotNil(t, during, "the marker is set before the first snapshot")
	require.Equal(t, int64(0), *during)
	require.Nil(t, importMarker(t, deps, "g1"), "cleared after the flip")
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
}

func TestImport_normalizationFailureLeavesGit(t *testing.T) {
	for _, stage := range []string{"before-commit", "after-commit"} {
		t.Run(stage, func(t *testing.T) {
			deps := newImportDeps(t, commentsBare(t))
			ran := false
			defer api.SetImportNormalizeHook(func(s string) {
				if s != stage {
					return
				}
				ran = true
				// before-commit: a conflicting write makes the guarded commit
				// fail; after-commit: a tampered file fails the re-verify.
				commitDirect(t, deps, "g1", "n.md", "tampered", "tamper")
				if stage == "before-commit" {
					commitDirect(t, deps, "g1", "n-comments.md", "tampered", "tamper")
				}
			})()
			_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
			require.Error(t, err)
			require.True(t, ran)
			require.Equal(t, "git", repoBackend(t, deps, "g1"))
			require.Equal(t, int64(0), snapshotHead(t, deps, "g1"), "head-0 content discarded")
			require.Nil(t, importMarker(t, deps, "g1"))
			require.False(t, api.MigratingRepos.IsLocked("g1"))
		})
	}
}

func TestImport_panicAfterFirstCommitCleansUp(t *testing.T) {
	deps := newJobsDeps(t)
	defer api.SetImportAfterCommitHook(func(int) { panic("boom") })()
	v := waitJob(t, deps, startJob(t, deps, `{"repo_ids":["g1"]}`))
	require.Equal(t, "failed", v.Repos[0].State)
	require.NotEmpty(t, v.Repos[0].Error)
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
	require.Equal(t, int64(0), snapshotHead(t, deps, "g1"), "rows of the panicked import removed")
	require.Nil(t, importMarker(t, deps, "g1"))
	require.False(t, api.MigratingRepos.IsLocked("g1"))
}

func TestImport_crashLeftoversDiscardedByNextImport(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	for i := 1; i <= 3; i++ {
		i := i
		commitHist(t, work, authorN(i), fmt.Sprintf("c%d", i), func(w string) {
			writeFiles(t, w, map[string]string{"a.md": fmt.Sprintf("v%d", i)})
		})
	}
	pushHist(t, work)
	deps := newImportDeps(t, bare)
	// A crashed history import: marker 0, two partial snapshots, no cleanup.
	zero := int64(0)
	require.NoError(t, deps.Store.SetImportStartHead(context.Background(), "g1", &zero))
	commitDirect(t, deps, "g1", "a.md", "v1", "c1")
	commitDirect(t, deps, "g1", "a.md", "v2", "c2")
	require.Equal(t, int64(2), snapshotHead(t, deps, "g1"))

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 3, res.Snapshots)
	var msgs []string
	for _, r := range snapshotRows(t, deps, "g1") {
		msgs = append(msgs, r.Msg)
	}
	require.Equal(t, []string{"c1", "c2", "c3"}, msgs, "exactly one clean import, no duplicated history")
	require.Equal(t, int64(3), snapshotHead(t, deps, "g1"))
	require.Nil(t, importMarker(t, deps, "g1"))
	requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
}

func TestImport_markerAboveZeroNeverDeletes(t *testing.T) {
	bare := newImportBare(t)
	pushToBare(t, bare, func(w string) { writeFiles(t, w, map[string]string{"a.md": "git"}) })
	deps := newImportDeps(t, bare)
	ctx := context.Background()
	// A rolled-back repo (snapshots 1-2 from its native life) whose earlier
	// import crashed after appending snapshot 3.
	commitDirect(t, deps, "g1", "a.md", "native 1", "n1")
	commitDirect(t, deps, "g1", "a.md", "native 2", "n2")
	commitDirect(t, deps, "g1", "a.md", "partial", "partial")
	two := int64(2)
	require.NoError(t, deps.Store.SetImportStartHead(ctx, "g1", &two))

	res, err := api.ImportToNative(ctx, deps, "g1", api.ImportOpts{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Snapshots)
	rows := snapshotRows(t, deps, "g1")
	require.Len(t, rows, 4)
	require.Equal(t, []string{"n1", "n2", "partial"}, []string{rows[0].Msg, rows[1].Msg, rows[2].Msg})
	require.Equal(t, []byte("git"), readHeadFile(t, deps, "g1", "a.md"))
	require.Nil(t, importMarker(t, deps, "g1"))

	// A failing import of such a repo deletes nothing either.
	require.NoError(t, deps.Store.SetContentBackend(ctx, "g1", "git"))
	commitDirect(t, deps, "g1", "a.md", "drift", "drift") // seq 5; the import then writes 6
	require.NoError(t, deps.Store.SetImportStartHead(ctx, "g1", &two))
	defer api.SetImportAfterCommitHook(func(int) { panic("boom") })()
	require.Panics(t, func() { _, _ = api.ImportToNative(ctx, deps, "g1", api.ImportOpts{}) })
	require.Equal(t, int64(6), snapshotHead(t, deps, "g1"), "nothing deleted; the partial append stays")
	require.Len(t, snapshotRows(t, deps, "g1"), 6)
	require.Equal(t, "git", repoBackend(t, deps, "g1"))
	require.Nil(t, importMarker(t, deps, "g1"))
	require.False(t, api.MigratingRepos.IsLocked("g1"))
}
