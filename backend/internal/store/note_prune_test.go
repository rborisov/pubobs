package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPruneEscapedGhostNotes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	s.UpsertUser(ctx, "u1", "a@x.com", "A")
	s.CreateRepo(ctx, "r1", "R", "https://x.com/r.git", "c", "main")

	note := func(path string) string {
		n, err := s.UpsertNote(ctx, "r1", path)
		require.NoError(t, err)
		return n.ID
	}
	ghost := note("R%26D/a.md")
	_, err := s.GetOrCreateNoteKey(ctx, ghost) // ghosts come from /key
	require.NoError(t, err)
	note("R&D/a.md")      // real, not yet synced, no escape
	note("100%.md")       // a literal % that is not an escape
	require.NoError(t, s.UpsertSnapshot(ctx, note("x%20y.md"), "<p/>", "{}", "u1", "1")) // synced under that name
	require.NoError(t, s.SetNoteShared(ctx, note("s%26t.md"), true, "k"))                // someone has a link

	n, err := s.PruneEscapedGhostNotes(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	notes, err := s.ListNotes(ctx, "r1")
	require.NoError(t, err)
	var paths []string
	for _, x := range notes {
		paths = append(paths, x.Path)
	}
	require.ElementsMatch(t, []string{"R&D/a.md", "100%.md", "x%20y.md", "s%26t.md"}, paths)
}
