package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/model"
	"github.com/pubobs/backend/internal/store"
	"github.com/stretchr/testify/require"
)

func TestAppendSnapshot_serializesBySeq(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, err := s.CreateRepo(ctx, "r1", "R", "", "", "main")
	require.NoError(t, err)

	head, err := s.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(0), head)

	row := func(seq, parent int64) model.SnapshotRow {
		return model.SnapshotRow{RepoID: "r1", Seq: seq, ParentSeq: parent,
			AuthorUserID: "guest:bob", Message: "m", FileCount: 3, CreatedAt: time.Now().UTC()}
	}
	require.NoError(t, s.AppendSnapshot(ctx, row(1, 0)))
	err = s.AppendSnapshot(ctx, row(1, 0))
	require.True(t, errors.Is(err, store.ErrSeqTaken), "got %v", err)
	require.NoError(t, s.AppendSnapshot(ctx, row(2, 1)))

	head, err = s.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(2), head)

	got, err := s.ListSnapshots(ctx, "r1", 1, 0)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, int64(2), got[0].Seq)
	require.Equal(t, int64(1), got[0].ParentSeq)
	require.Equal(t, 3, got[0].FileCount)

	got, err = s.ListSnapshots(ctx, "r1", 10, 2)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, int64(1), got[0].Seq)
}

func TestRepoDefaultsToGitBackend(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	r, err := s.CreateRepo(ctx, "r1", "R", "", "", "main")
	require.NoError(t, err)
	require.Equal(t, "git", r.ContentBackend)

	require.NoError(t, s.SetContentBackend(ctx, "r1", "s3"))
	got, err := s.ListReposByBackend(ctx, "s3")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "s3", got[0].ContentBackend)
	got, err = s.ListReposByBackend(ctx, "git")
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestStoreDeleteRepoSnapshots(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"r1", "r2"} {
		_, err := s.CreateRepo(ctx, id, id, "", "", "main")
		require.NoError(t, err)
		require.NoError(t, s.AppendSnapshot(ctx, model.SnapshotRow{RepoID: id, Seq: 1, AuthorUserID: "u", Message: "m"}))
		require.NoError(t, s.AppendSnapshot(ctx, model.SnapshotRow{RepoID: id, Seq: 2, ParentSeq: 1, AuthorUserID: "u", Message: "m"}))
	}
	require.NoError(t, s.DeleteRepoSnapshots(ctx, "r1"))
	head, err := s.SnapshotHead(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, int64(0), head)
	head, err = s.SnapshotHead(ctx, "r2")
	require.NoError(t, err)
	require.Equal(t, int64(2), head)
	require.NoError(t, s.DeleteRepoSnapshots(ctx, "nope")) // no rows: not an error
}

func TestImportStartHeadMarker(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, err := s.CreateRepo(ctx, "r1", "R", "", "", "main")
	require.NoError(t, err)

	got, err := s.GetImportStartHead(ctx, "r1")
	require.NoError(t, err)
	require.Nil(t, got, "a new repo has no unfinished import")

	for _, v := range []int64{0, 7} {
		v := v
		require.NoError(t, s.SetImportStartHead(ctx, "r1", &v))
		got, err = s.GetImportStartHead(ctx, "r1")
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, v, *got)
	}
	require.NoError(t, s.SetImportStartHead(ctx, "r1", nil))
	got, err = s.GetImportStartHead(ctx, "r1")
	require.NoError(t, err)
	require.Nil(t, got)

	_, err = s.GetImportStartHead(ctx, "nope")
	require.Error(t, err, "unknown repo")
}

func TestSetContentBackend_clearsImportMarkerAtomically(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, err := s.CreateRepo(ctx, "r1", "R", "https://x/r.git", "", "main")
	require.NoError(t, err)
	zero := int64(0)
	require.NoError(t, s.SetImportStartHead(ctx, "r1", &zero))

	require.NoError(t, s.SetContentBackend(ctx, "r1", "native"))
	got, err := s.GetImportStartHead(ctx, "r1")
	require.NoError(t, err)
	require.Nil(t, got, "the flip must clear the import marker in the same statement")
	r, err := s.GetRepo(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "native", r.ContentBackend)
}

func TestSetContentBackend_unknownRepoErrors(t *testing.T) {
	s := newTestStore(t)
	require.Error(t, s.SetContentBackend(context.Background(), "nope", "native"))
}

func TestCreateRepoWithBackend(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	r, err := s.CreateRepoWithBackend(ctx, "r1", "R", "", "", "main", "native")
	require.NoError(t, err)
	require.Equal(t, "native", r.ContentBackend)
	require.Equal(t, "", r.RemoteURL)

	g, err := s.CreateRepoWithBackend(ctx, "r2", "R2", "https://x/r.git", "c", "main", "git")
	require.NoError(t, err)
	require.Equal(t, "git", g.ContentBackend)

	_, err = s.CreateRepoWithBackend(ctx, "r3", "R3", "", "", "main", "")
	require.Error(t, err, "a backend is required")
}

func TestSnapshotChanges_recordQueryDelete(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for seq := int64(1); seq <= 3; seq++ {
		require.NoError(t, s.AppendSnapshot(ctx, model.SnapshotRow{RepoID: "r1", Seq: seq, ParentSeq: seq - 1,
			AuthorUserID: "u", Message: "m", CreatedAt: at}))
	}
	pending, err := s.UnindexedSeqs(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3}, pending)

	change := func(path, kind string) []model.SnapshotChange {
		return []model.SnapshotChange{{Path: path, Kind: kind}}
	}
	require.NoError(t, s.RecordChanges(ctx, "r1", 1, change("a.md", "added")))
	require.NoError(t, s.RecordChanges(ctx, "r1", 2, change("b.md", "added")))
	require.NoError(t, s.RecordChanges(ctx, "r1", 3, change("a.md", "modified")))
	require.NoError(t, s.RecordChanges(ctx, "r1", 3, change("a.md", "modified"))) // repeat replaces

	pending, err = s.UnindexedSeqs(ctx, "r1")
	require.NoError(t, err)
	require.Empty(t, pending)
	got, err := s.FileVersions(ctx, "r1", "a.md", 10, 0)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, int64(3), got[0].Seq)
	require.Equal(t, "modified", got[0].Kind)
	require.Equal(t, "u", got[0].AuthorUserID)
	require.Equal(t, "m", got[0].Message)
	require.True(t, got[0].CreatedAt.Equal(at))
	got, err = s.FileVersions(ctx, "r1", "a.md", 10, 3)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, int64(1), got[0].Seq)

	require.NoError(t, s.DeleteRepoSnapshots(ctx, "r1"))
	got, err = s.FileVersions(ctx, "r1", "a.md", 10, 0)
	require.NoError(t, err)
	require.Empty(t, got)
}
