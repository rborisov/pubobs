package contentstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/renderstore"
	"github.com/stretchr/testify/require"
)

func commitFile(t *testing.T, s *Store, path, content string) int64 {
	t.Helper()
	seq, err := s.Commit(context.Background(), "r1", []Change{{Path: path, Content: []byte(content)}}, "u", "m", false)
	require.NoError(t, err)
	return seq
}

func manifestBytes(t *testing.T, rs renderstore.RenderStore, seq int64) string {
	t.Helper()
	key, err := manifestKey(seq)
	require.NoError(t, err)
	data, err := rs.Read("r1", key)
	require.NoError(t, err)
	return string(data)
}

// rewind drops every index row above keep, like restoring an older database.
func rewind(idx *fakeIndex, keep int64) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for seq := range idx.rows["r1"] {
		if seq > keep {
			delete(idx.rows["r1"], seq)
		}
	}
}

func TestCommit_refusesWhenStorageAhead(t *testing.T) {
	for _, keep := range []int64{1, 0} {
		e := newEnv(t)
		for _, c := range []string{"1", "2", "3"} {
			commitFile(t, e.s, "a.md", c)
		}
		rewind(e.idx, keep)
		two, three := manifestBytes(t, e.inner, 2), manifestBytes(t, e.inner, 3)

		_, err := e.s.Commit(context.Background(), "r1", []Change{{Path: "a.md", Content: []byte("new")}}, "u", "m", false)

		require.ErrorIs(t, err, ErrHistoryBehind, "keep=%d", keep)
		require.Equal(t, two, manifestBytes(t, e.inner, 2))
		require.Equal(t, three, manifestBytes(t, e.inner, 3))
		head, err := e.idx.SnapshotHead(context.Background(), "r1")
		require.NoError(t, err)
		require.Equal(t, keep, head)
	}
}

func TestCommit_replacesSingleOrphan(t *testing.T) {
	e := newEnv(t)
	commitFile(t, e.s, "a.md", "1")
	commitFile(t, e.s, "a.md", "2")
	rewind(e.idx, 1)

	require.Equal(t, int64(2), commitFile(t, e.s, "a.md", "other"))
}

type readFails struct {
	renderstore.RenderStore
	substr string
}

func (r readFails) Read(repoID, key string) ([]byte, error) {
	if r.substr != "" && strings.Contains(key, r.substr) {
		return nil, errors.New("injected read failure")
	}
	return r.RenderStore.Read(repoID, key)
}

func TestCommit_failsWhenStorageAheadCheckCannotRead(t *testing.T) {
	e := newEnv(t)
	commitFile(t, e.s, "a.md", "1")
	commitFile(t, e.s, "a.md", "2")
	rewind(e.idx, 1)
	before := manifestBytes(t, e.inner, 2)
	third, err := manifestKey(3)
	require.NoError(t, err)
	s := New(readFails{RenderStore: e.fs, substr: third}, e.idx)

	_, err = s.Commit(context.Background(), "r1", []Change{{Path: "a.md", Content: []byte("new")}}, "u", "m", false)

	require.ErrorContains(t, err, "injected read failure")
	require.Equal(t, before, manifestBytes(t, e.inner, 2))
}
