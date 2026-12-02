package api_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/stretchr/testify/require"
)

func TestSweepStaleImportTemps(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	mk := func(name string, age time.Time) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Join(p, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(p, ".git", "config"), []byte("url = https://u:secret@x/r.git"), 0o600))
		require.NoError(t, os.Chtimes(p, age, age))
		return p
	}
	stale1 := mk("pubobs-import-111", old)
	stale2 := mk("pubobs-import-222", old)
	fresh := mk("pubobs-import-333", time.Now())
	otherPrefix := mk("pubobs-lsremote-444", old)
	lookalike := mk("xpubobs-import-555", old)

	// A stale-looking symlink to a directory outside: neither it nor its
	// target may be removed.
	outside := t.TempDir()
	victim := filepath.Join(outside, "keep.txt")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o644))
	link := filepath.Join(dir, "pubobs-import-link")
	require.NoError(t, os.Symlink(outside, link))
	// A plain file with the prefix is not a clone directory.
	file := filepath.Join(dir, "pubobs-import-file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	require.NoError(t, os.Chtimes(file, old, old))

	n, err := api.SweepStaleImportTemps(dir, time.Hour)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	for _, p := range []string{stale1, stale2} {
		_, err := os.Lstat(p)
		require.True(t, os.IsNotExist(err), p)
	}
	for _, p := range []string{fresh, otherPrefix, lookalike, link, victim, file} {
		_, err := os.Lstat(p)
		require.NoError(t, err, p)
	}

	n, err = api.SweepStaleImportTemps(filepath.Join(dir, "missing"), time.Hour)
	require.NoError(t, err)
	require.Equal(t, 0, n)
}
