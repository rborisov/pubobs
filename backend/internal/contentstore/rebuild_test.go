package contentstore

import (
	"context"
	"errors"
	"testing"

	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

func rebuild(t *testing.T, s *Store) RebuildResult {
	t.Helper()
	res, err := s.Rebuild(context.Background(), "r1")
	require.NoError(t, err)
	return res
}

func headSeqOf(t *testing.T, idx *fakeIndex) int64 {
	t.Helper()
	head, err := idx.SnapshotHead(context.Background(), "r1")
	require.NoError(t, err)
	return head
}

func TestRebuild_lostChangeIndex(t *testing.T) {
	e := newEnv(t)
	threeChanges(t, e)
	e.idx.forgetChanges()

	require.Equal(t, RebuildResult{Read: 4, Restored: 0}, rebuild(t, e.s))
	require.Equal(t, threeVersions, versions(t, e.idx, "a.md"))
}

func TestRebuild_fillsGapWithManifestDetails(t *testing.T) {
	e := newEnv(t)
	for _, c := range []string{"1", "2", "3"} {
		commitFile(t, e.s, "a.md", c)
	}
	want, ok := e.idx.row("r1", 2)
	require.True(t, ok)
	e.idx.mu.Lock()
	delete(e.idx.rows["r1"], 2)
	e.idx.mu.Unlock()

	require.Equal(t, RebuildResult{Read: 3, Restored: 1}, rebuild(t, e.s))

	got, ok := e.idx.row("r1", 2)
	require.True(t, ok)
	require.Equal(t, want.ParentSeq, got.ParentSeq)
	require.Equal(t, want.AuthorUserID, got.AuthorUserID)
	require.Equal(t, want.Message, got.Message)
	require.Equal(t, want.FileCount, got.FileCount)
	require.True(t, want.CreatedAt.Equal(got.CreatedAt))
}

func TestRebuild_tailAboveHead(t *testing.T) {
	cases := []struct {
		name           string
		keep, wantHead int64
	}{
		{"two ahead are adopted", 1, 3},
		{"one ahead is left alone", 2, 2},
		{"empty index takes all", 0, 3},
	}
	for _, c := range cases {
		e := newEnv(t)
		for _, v := range []string{"1", "2", "3"} {
			commitFile(t, e.s, "a.md", v)
		}
		rewind(e.idx, c.keep)

		rebuild(t, e.s)

		require.Equal(t, c.wantHead, headSeqOf(t, e.idx), c.name)
		require.Equal(t, 0, rebuild(t, e.s).Restored, c.name)
	}
}

func TestRebuild_thenCommitContinues(t *testing.T) {
	e := newEnv(t)
	for _, v := range []string{"1", "2", "3"} {
		commitFile(t, e.s, "a.md", v)
	}
	rewind(e.idx, 1)
	rebuild(t, e.s)

	require.Equal(t, int64(4), commitFile(t, e.s, "a.md", "4"))
}

func TestRebuild_readErrorFails(t *testing.T) {
	e := newEnv(t)
	commitFile(t, e.s, "a.md", "1")
	commitFile(t, e.s, "a.md", "2")
	key, err := manifestKey(2)
	require.NoError(t, err)

	_, err = New(readFails{RenderStore: e.fs, substr: key}, e.idx).Rebuild(context.Background(), "r1")

	require.ErrorContains(t, err, "injected read failure")
}

// An interrupted rebuild must leave the retry able to adopt the whole tail.
func TestRebuild_interruptedKeepsTheNewest(t *testing.T) {
	cases := map[string]func(e *testEnv) *Store{
		"read of the last manifest fails": func(e *testEnv) *Store {
			key, err := manifestKey(4)
			require.NoError(t, err)
			return New(readFails{RenderStore: e.fs, substr: key}, e.idx)
		},
		"writing a row fails": func(e *testEnv) *Store {
			failed := false
			e.idx.appendErr = func(row model.SnapshotRow) error {
				if row.Seq == 3 && !failed {
					failed = true
					return errors.New("injected append failure")
				}
				return nil
			}
			return e.s
		},
	}
	for name, broken := range cases {
		e := newEnv(t)
		for _, v := range []string{"1", "2", "3", "4"} {
			commitFile(t, e.s, "a.md", v)
		}
		rewind(e.idx, 1)

		_, err := broken(e).Rebuild(context.Background(), "r1")
		require.Error(t, err, name)
		rebuild(t, e.s)

		require.Equal(t, int64(4), headSeqOf(t, e.idx), name)
		for seq := int64(1); seq <= 4; seq++ {
			_, ok := e.idx.row("r1", seq)
			require.True(t, ok, "%s: seq %d", name, seq)
		}
	}
}
