package contentstore

import (
	"context"
	"fmt"
	"testing"

	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

func versions(t *testing.T, idx *fakeIndex, path string) []string {
	t.Helper()
	got, err := idx.FileVersions(context.Background(), "r1", path, 0, 0)
	require.NoError(t, err)
	out := []string{}
	for _, v := range got {
		out = append(out, fmt.Sprintf("%d %s", v.Seq, v.Kind))
	}
	return out
}

// threeChanges writes seq 1 add, 2 modify, 3 delete, 4 an empty forced commit.
func threeChanges(t *testing.T, e *testEnv) {
	t.Helper()
	ctx := context.Background()
	commitFile(t, e.s, "a.md", "1")
	commitFile(t, e.s, "a.md", "2")
	_, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Delete: true}}, "u", "m", false)
	require.NoError(t, err)
	_, err = e.s.Restore(ctx, "r1", 3, "", "u")
	require.NoError(t, err)
}

var threeVersions = []string{"3 deleted", "2 modified", "1 added"}

func TestCommit_indexesChanges(t *testing.T) {
	e := newEnv(t)
	threeChanges(t, e)

	require.Equal(t, threeVersions, versions(t, e.idx, "a.md"))
	pending, err := e.idx.UnindexedSeqs(context.Background(), "r1")
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestIndexPending_fillsOldSnapshots(t *testing.T) {
	e := newEnv(t)
	threeChanges(t, e)
	e.idx.forgetChanges()

	require.NoError(t, e.s.IndexPending(context.Background(), "r1"))
	require.NoError(t, e.s.IndexPending(context.Background(), "r1"))

	require.Equal(t, threeVersions, versions(t, e.idx, "a.md"))
}

func TestIndexPending_skipsMissingManifest(t *testing.T) {
	e := newEnv(t)
	commitFile(t, e.s, "a.md", "1")
	commitFile(t, e.s, "b.md", "1")
	e.idx.forgetChanges()
	key, err := manifestKey(2)
	require.NoError(t, err)
	require.NoError(t, e.inner.Delete("r1", key))

	require.NoError(t, e.s.IndexPending(context.Background(), "r1"))

	require.Equal(t, []string{"1 added"}, versions(t, e.idx, "a.md"))
	pending, err := e.idx.UnindexedSeqs(context.Background(), "r1")
	require.NoError(t, err)
	require.Equal(t, []int64{2}, pending)
}

func TestCommit_succeedsWhenIndexingFails(t *testing.T) {
	e := newEnv(t)
	e.idx.recordErr = model.ErrSeqTaken

	require.Equal(t, int64(1), commitFile(t, e.s, "a.md", "1"))
}
