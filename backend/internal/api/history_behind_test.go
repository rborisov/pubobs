package api_test

import (
	"context"
	"testing"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

const behindText = `server history is behind its storage; ask an editor to run \"Rebuild history\" in the web UI`

// rewindToFirst leaves only snapshot 1 indexed, like an older database backup.
func rewindToFirst(t *testing.T, deps *api.Deps) {
	t.Helper()
	ctx := context.Background()
	rows, err := deps.Store.ListSnapshots(ctx, "r1", 0, 0)
	require.NoError(t, err)
	require.NoError(t, deps.Store.DeleteRepoSnapshots(ctx, "r1"))
	first := rows[len(rows)-1]
	require.NoError(t, deps.Store.AppendSnapshot(ctx, model.SnapshotRow{
		RepoID: "r1", Seq: first.Seq, AuthorUserID: first.AuthorUserID, Message: first.Message, FileCount: first.FileCount,
	}))
}

func TestHistoryBehind_syncAndCommentAnswer503(t *testing.T) {
	deps := newNativeDeps(t)
	ver := nativeNote(t, deps, "n.md", "# one")
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("2")})
	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("3")})
	rewindToFirst(t, deps)

	rr := nativeReq(t, deps, "u2", "POST", "/api/repos/r1/sync",
		`{"versioned":true,"files":[{"path":"b.md","md_content":"x","encrypted_html":"","frontmatter":{},"base_ver":""}],"assets":[],"data_files":[],"deleted_paths":[]}`)
	require.Equal(t, 503, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), behindText)

	rr = nativeReq(t, deps, "u2", "POST", "/api/repos/r1/notes/n.md/comments", cbody("hi", ver))
	require.Equal(t, 503, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), behindText)
}
