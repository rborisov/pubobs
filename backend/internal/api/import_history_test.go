package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/stretchr/testify/require"
)

// histAuthor is the identity and time of one fixture commit.
type histAuthor struct {
	name, email string
	when        time.Time
}

// gitAs runs git in dir as author a (committer is fixed and a day later, so
// author and committer time differ).
func gitAs(t *testing.T, dir string, a histAuthor, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+a.name, "GIT_AUTHOR_EMAIL="+a.email,
		"GIT_AUTHOR_DATE="+a.when.Format(time.RFC3339),
		"GIT_COMMITTER_NAME=Committer", "GIT_COMMITTER_EMAIL=c@x.com",
		"GIT_COMMITTER_DATE="+a.when.Add(24*time.Hour).Format(time.RFC3339),
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// newHistWork returns an empty work tree on main whose origin is bare.
func newHistWork(t *testing.T, bare string) string {
	t.Helper()
	work := t.TempDir()
	gitIn(t, work, "init", "--initial-branch=main", ".")
	gitIn(t, work, "remote", "add", "origin", bare)
	return work
}

var histBase = time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC)

func authorN(i int) histAuthor {
	return histAuthor{
		name:  fmt.Sprintf("Author %d", i),
		email: fmt.Sprintf("Author%d@Example.COM", i),
		when:  histBase.Add(time.Duration(i) * time.Hour),
	}
}

// commitHist applies edit, stages everything and commits as a (empty commits
// allowed). Returns the new commit sha.
func commitHist(t *testing.T, work string, a histAuthor, msg string, edit func(w string)) string {
	t.Helper()
	if edit != nil {
		edit(work)
	}
	gitIn(t, work, "add", "-A")
	gitAs(t, work, a, "commit", "--allow-empty", "-q", "-m", msg)
	return gitIn(t, work, "rev-parse", "HEAD")
}

func pushHist(t *testing.T, work string) {
	t.Helper()
	gitIn(t, work, "push", "-q", "-f", "origin", "HEAD:main")
}

func manifestAt(t *testing.T, deps *api.Deps, id string, seq int64) *contentstore.Manifest {
	t.Helper()
	cs, err := deps.Content(context.Background(), id)
	require.NoError(t, err)
	m, err := cs.Manifest(context.Background(), id, seq)
	require.NoError(t, err)
	require.NotNil(t, m, "manifest %d", seq)
	return m
}

func manifestPaths(m *contentstore.Manifest) []string {
	out := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out
}

// snapshotRows returns the repo's snapshot rows oldest first.
func snapshotRows(t *testing.T, deps *api.Deps, id string) []snapRow {
	t.Helper()
	rows, err := deps.Store.ListSnapshots(context.Background(), id, 1000, 0)
	require.NoError(t, err)
	out := make([]snapRow, len(rows))
	for i, r := range rows {
		out[len(rows)-1-i] = snapRow{Seq: r.Seq, Author: r.AuthorUserID, Msg: r.Message, CreatedAt: r.CreatedAt, FileCount: r.FileCount}
	}
	return out
}

type snapRow struct {
	Seq         int64
	Author, Msg string
	CreatedAt   time.Time
	FileCount   int
}

// requireHeadEqualsGit checks that the native head holds exactly the files of
// git rev in work, with git's blob SHAs.
func requireHeadEqualsGit(t *testing.T, deps *api.Deps, id, work, rev string) {
	t.Helper()
	out := gitIn(t, work, "ls-tree", "-r", "--full-tree", rev)
	want := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		meta, path, _ := strings.Cut(line, "\t")
		want[path] = strings.Fields(meta)[2]
	}
	m := importHead(t, deps, id)
	got := map[string]string{}
	for _, f := range m.Files {
		got[f.Path] = f.Ver
	}
	require.Equal(t, want, got)
}

func TestImport_withHistoryReplaysFirstParentCapped(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	shas := make([]string, 13)
	for i := 1; i <= 12; i++ {
		i := i
		shas[i] = commitHist(t, work, authorN(i), fmt.Sprintf("subject %d\n\nbody line %d\nmore", i, i), func(w string) {
			writeFiles(t, w, map[string]string{
				fmt.Sprintf("f%02d.md", i): fmt.Sprintf("v%d", i),
				"common.md":                fmt.Sprintf("c%d", i),
			})
		})
	}
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true, MaxCommits: 5})
	require.NoError(t, err)
	require.Equal(t, 5, res.Snapshots)
	require.Equal(t, 5, res.HistoryCommits)
	require.Equal(t, 13, res.Files)
	require.Equal(t, shas[12], res.HeadSHA)
	require.Equal(t, 0, res.SkippedHistoryTotal)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))

	rows := snapshotRows(t, deps, "g1")
	require.Len(t, rows, 5)
	for k, r := range rows {
		i := 8 + k // commits 8..12, oldest first
		a := authorN(i)
		require.Equal(t, int64(k+1), r.Seq)
		require.Equal(t, fmt.Sprintf("subject %d", i), r.Msg)
		require.Equal(t, "git:"+strings.ToLower(a.email), r.Author)
		require.True(t, a.when.Equal(r.CreatedAt), "seq %d: author time %v, got %v", r.Seq, a.when, r.CreatedAt)
		require.Equal(t, 1+i, r.FileCount)

		m := manifestAt(t, deps, "g1", r.Seq)
		require.Equal(t, a.name, m.Author)
		require.Equal(t, fmt.Sprintf("subject %d", i), m.Message)
		require.True(t, a.when.Equal(m.CreatedAt))
		requireTreeAt(t, deps, work, shas[i], r.Seq)
	}
	requireHeadEqualsGit(t, deps, "g1", work, "HEAD")

	t.Run("default cap and clamp", func(t *testing.T) {
		for _, max := range []int{0, 1_000_000} {
			deps := newImportDeps(t, bare)
			res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true, MaxCommits: max})
			require.NoError(t, err, max)
			require.Equal(t, 12, res.Snapshots, max)
			requireTreeAt(t, deps, work, shas[1], 1)
		}
	})
	t.Run("negative rejected", func(t *testing.T) {
		deps := newImportDeps(t, bare)
		_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true, MaxCommits: -1})
		require.ErrorContains(t, err, "max_commits")
		require.Equal(t, "git", repoBackend(t, deps, "g1"))
	})
}

// requireTreeAt checks snapshot seq holds exactly git commit rev's tree.
func requireTreeAt(t *testing.T, deps *api.Deps, work, rev string, seq int64) {
	t.Helper()
	out := gitIn(t, work, "ls-tree", "-r", "--full-tree", rev)
	want := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		meta, path, _ := strings.Cut(line, "\t")
		want[path] = strings.Fields(meta)[2]
	}
	got := map[string]string{}
	for _, f := range manifestAt(t, deps, "g1", seq).Files {
		got[f.Path] = f.Ver
	}
	require.Equal(t, want, got, "snapshot %d vs %s", seq, rev)
}

func TestImport_historyMergeCommitCollapses(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	c1 := commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	gitIn(t, work, "checkout", "-q", "-b", "side")
	commitHist(t, work, authorN(2), "side 1", func(w string) { writeFiles(t, w, map[string]string{"side.md": "s1"}) })
	commitHist(t, work, authorN(3), "side 2", func(w string) { writeFiles(t, w, map[string]string{"side.md": "s2"}) })
	gitIn(t, work, "checkout", "-q", "main")
	c2 := commitHist(t, work, authorN(4), "c2", func(w string) { writeFiles(t, w, map[string]string{"b.md": "b"}) })
	gitAs(t, work, authorN(5), "merge", "-q", "--no-ff", "-m", "merge side", "side")
	merge := gitIn(t, work, "rev-parse", "HEAD")
	// A merge that keeps main's tree (strategy "ours") changes nothing.
	gitIn(t, work, "checkout", "-q", "-b", "other", c1)
	commitHist(t, work, authorN(6), "other", func(w string) { writeFiles(t, w, map[string]string{"o.md": "o"}) })
	gitIn(t, work, "checkout", "-q", "main")
	gitAs(t, work, authorN(7), "merge", "-q", "-s", "ours", "-m", "merge other (ours)", "other")
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 3, res.Snapshots)
	require.Equal(t, 4, res.HistoryCommits, "c1, c2, merge, ours-merge (side commits are not on the first-parent chain)")
	rows := snapshotRows(t, deps, "g1")
	require.Len(t, rows, 3)
	require.Equal(t, []string{"c1", "c2", "merge side"}, []string{rows[0].Msg, rows[1].Msg, rows[2].Msg})
	requireTreeAt(t, deps, work, c1, 1)
	requireTreeAt(t, deps, work, c2, 2)
	requireTreeAt(t, deps, work, merge, 3)
	require.Equal(t, []byte("s2"), readHeadFile(t, deps, "g1", "side.md"))
	requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
}

func TestImport_historyEmptyCommitNoSnapshot(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	commitHist(t, work, authorN(2), "empty", nil)
	commitHist(t, work, authorN(3), "c3", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a2"}) })
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 2, res.Snapshots)
	require.Equal(t, 3, res.HistoryCommits)
	rows := snapshotRows(t, deps, "g1")
	require.Equal(t, []string{"c1", "c3"}, []string{rows[0].Msg, rows[1].Msg})
}

func TestImport_historyDeletesAndRenames(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	c1 := commitHist(t, work, authorN(1), "add", func(w string) {
		writeFiles(t, w, map[string]string{"a.md": "aaa", "dir/b.md": "bbb"})
	})
	c2 := commitHist(t, work, authorN(2), "delete a", func(w string) { require.NoError(t, os.Remove(filepath.Join(w, "a.md"))) })
	c3 := commitHist(t, work, authorN(3), "re-add a", func(w string) { writeFiles(t, w, map[string]string{"a.md": "aaa"}) })
	gitIn(t, work, "mv", "dir/b.md", "c.md")
	c4 := commitHist(t, work, authorN(4), "rename b", nil)
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 4, res.Snapshots)
	for i, rev := range []string{c1, c2, c3, c4} {
		requireTreeAt(t, deps, work, rev, int64(i+1))
	}
	require.Equal(t, []string{"a.md", "dir/b.md"}, manifestPaths(manifestAt(t, deps, "g1", 1)))
	require.Equal(t, []string{"dir/b.md"}, manifestPaths(manifestAt(t, deps, "g1", 2)))
	require.Equal(t, []string{"a.md", "dir/b.md"}, manifestPaths(manifestAt(t, deps, "g1", 3)))
	require.Equal(t, []string{"a.md", "c.md"}, manifestPaths(manifestAt(t, deps, "g1", 4)))
	require.Equal(t, []byte("bbb"), readHeadFile(t, deps, "g1", "c.md"))
}

func TestImport_historySkipsHistoricalSymlinkButFailsOnHeadSymlink(t *testing.T) {
	t.Run("historical symlink, submodule and bad path are skipped", func(t *testing.T) {
		bare := newImportBare(t)
		work := newHistWork(t, bare)
		sub := newImportBare(t)
		subSHA := pushToBare(t, sub, func(w string) { writeFiles(t, w, map[string]string{"s.md": "s"}) })
		c1 := commitHist(t, work, authorN(1), "with link", func(w string) {
			writeFiles(t, w, map[string]string{"a.md": "a", `bad\name.md`: "x"})
			require.NoError(t, os.Symlink("a.md", filepath.Join(w, "link.md")))
		})
		require.NoError(t, os.MkdirAll(filepath.Join(work, "vendor", "sub"), 0755))
		gitIn(t, work, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",vendor/sub")
		c2 := commitHist(t, work, authorN(2), "add gitlink", func(w string) { writeFiles(t, w, map[string]string{"b.md": "b"}) })
		commitHist(t, work, authorN(3), "remove them", func(w string) {
			require.NoError(t, os.Remove(filepath.Join(w, "link.md")))
			require.NoError(t, os.Remove(filepath.Join(w, `bad\name.md`)))
			gitIn(t, w, "rm", "-q", "--cached", "vendor/sub")
		})
		pushHist(t, work)
		deps := newImportDeps(t, bare)

		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.NoError(t, err)
		// The third commit only removes skipped entries: its representable
		// tree equals the second's, so it writes no snapshot.
		require.Equal(t, 2, res.Snapshots)
		require.Equal(t, 3, res.HistoryCommits)
		// Each unrepresentable entry is reported once, at the commit it appears in.
		require.Equal(t, 3, res.SkippedHistoryTotal)
		require.ElementsMatch(t, []string{c1[:7] + ":link.md", c1[:7] + `:bad\name.md`, c2[:7] + ":vendor/sub"}, res.SkippedHistoryEntries)
		require.Equal(t, []string{"a.md"}, manifestPaths(manifestAt(t, deps, "g1", 1)))
		require.Equal(t, []string{"a.md", "b.md"}, manifestPaths(manifestAt(t, deps, "g1", 2)))
		requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
		require.Equal(t, "native", repoBackend(t, deps, "g1"))
	})

	t.Run("examples are capped at 50", func(t *testing.T) {
		bare := newImportBare(t)
		work := newHistWork(t, bare)
		commitHist(t, work, authorN(1), "links", func(w string) {
			for i := 0; i < 60; i++ {
				require.NoError(t, os.Symlink("x", filepath.Join(w, fmt.Sprintf("l%02d", i))))
			}
			writeFiles(t, w, map[string]string{"a.md": "a"})
		})
		commitHist(t, work, authorN(2), "unlink", func(w string) {
			for i := 0; i < 60; i++ {
				require.NoError(t, os.Remove(filepath.Join(w, fmt.Sprintf("l%02d", i))))
			}
		})
		pushHist(t, work)
		deps := newImportDeps(t, bare)
		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.NoError(t, err)
		require.Equal(t, 60, res.SkippedHistoryTotal)
		require.Len(t, res.SkippedHistoryEntries, 50)
	})

	t.Run("head symlink fails the import", func(t *testing.T) {
		bare := newImportBare(t)
		work := newHistWork(t, bare)
		commitHist(t, work, authorN(1), "a", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
		commitHist(t, work, authorN(2), "link", func(w string) { require.NoError(t, os.Symlink("a.md", filepath.Join(w, "link.md"))) })
		pushHist(t, work)
		deps := newImportDeps(t, bare)
		_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.Error(t, err)
		require.Contains(t, err.Error(), strconv.Quote("link.md"))
		require.Equal(t, "git", repoBackend(t, deps, "g1"))
		require.Equal(t, int64(0), snapshotHead(t, deps, "g1"))
	})
}

func TestImport_historyHeadMovedAppendsOrRedoes(t *testing.T) {
	t.Run("fast-forward appends only the new commits", func(t *testing.T) {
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
		var newHead string
		defer api.SetImportAfterCommitHook(func(attempt int) {
			if attempt == 1 {
				commitHist(t, work, authorN(4), "c4", func(w string) { writeFiles(t, w, map[string]string{"b.md": "b"}) })
				newHead = commitHist(t, work, authorN(5), "c5", func(w string) { require.NoError(t, os.Remove(filepath.Join(w, "a.md"))) })
				pushHist(t, work)
			}
		})()

		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.NoError(t, err)
		require.Equal(t, newHead, res.HeadSHA)
		require.Equal(t, 5, res.Snapshots)
		require.Equal(t, 5, res.HistoryCommits)
		rows := snapshotRows(t, deps, "g1")
		var msgs []string
		for _, r := range rows {
			msgs = append(msgs, r.Msg)
		}
		require.Equal(t, []string{"c1", "c2", "c3", "c4", "c5"}, msgs)
		requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
		require.Equal(t, "native", repoBackend(t, deps, "g1"))
	})

	t.Run("rewritten history appends the new head only", func(t *testing.T) {
		bare := newImportBare(t)
		work := newHistWork(t, bare)
		base := commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
		commitHist(t, work, authorN(2), "c2", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a2"}) })
		pushHist(t, work)
		deps := newImportDeps(t, bare)
		defer api.SetImportAfterCommitHook(func(attempt int) {
			if attempt == 1 {
				gitIn(t, work, "reset", "-q", "--hard", base)
				commitHist(t, work, authorN(3), "rewritten", func(w string) { writeFiles(t, w, map[string]string{"z.md": "z"}) })
				commitHist(t, work, authorN(4), "rewritten 2", func(w string) { writeFiles(t, w, map[string]string{"y.md": "y"}) })
				pushHist(t, work)
			}
		})()
		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.NoError(t, err)
		require.Equal(t, 3, res.Snapshots)
		rows := snapshotRows(t, deps, "g1")
		require.Equal(t, "rewritten 2", rows[2].Msg)
		requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
	})

	t.Run("moved twice fails and removes the snapshots", func(t *testing.T) {
		bare := newImportBare(t)
		work := newHistWork(t, bare)
		commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
		pushHist(t, work)
		deps := newImportDeps(t, bare)
		n := 0
		defer api.SetImportAfterCommitHook(func(int) {
			n++
			commitHist(t, work, authorN(1+n), fmt.Sprintf("m%d", n), func(w string) {
				writeFiles(t, w, map[string]string{"a.md": strings.Repeat("a", n+1)})
			})
			pushHist(t, work)
		})()
		_, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.ErrorContains(t, err, "kept moving")
		require.Equal(t, 2, n)
		require.Equal(t, "git", repoBackend(t, deps, "g1"))
		require.Equal(t, int64(0), snapshotHead(t, deps, "g1"))
	})
}

func TestImport_historyMemoryBoundedPerCommit(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	ten := map[string]string{}
	for i := 0; i < 10; i++ {
		ten[fmt.Sprintf("f%d.md", i)] = fmt.Sprintf("content %d", i)
	}
	ten["dup.md"] = "content 0" // same blob as f0.md: read once
	c1 := commitHist(t, work, authorN(1), "ten", func(w string) { writeFiles(t, w, ten) })
	c2 := commitHist(t, work, authorN(2), "one", func(w string) { writeFiles(t, w, map[string]string{"f1.md": "changed"}) })
	commitHist(t, work, authorN(3), "empty", nil)
	c4 := commitHist(t, work, authorN(4), "two+del", func(w string) {
		writeFiles(t, w, map[string]string{"f2.md": "x2", "new.md": "n"})
		require.NoError(t, os.Remove(filepath.Join(w, "f3.md")))
	})
	commitHist(t, work, authorN(5), "delete only", func(w string) { require.NoError(t, os.Remove(filepath.Join(w, "f4.md"))) })
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	type batch struct {
		commit string
		n      int
	}
	var batches []batch
	defer api.SetImportBlobBatchHook(func(commit string, shas []string) {
		batches = append(batches, batch{commit, len(shas)})
	})()
	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 4, res.Snapshots)
	require.Equal(t, []batch{{c1, 10}, {c2, 1}, {c4, 2}}, batches,
		"one blob batch per changed commit, holding only that commit's new blobs")
	requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
}

func TestImport_retryCleanupHeadZeroVsNonZero(t *testing.T) {
	failTwice := func(t *testing.T, work string) func() {
		n := 0
		return api.SetImportAfterCommitHook(func(int) {
			n++
			commitHist(t, work, authorN(10+n), fmt.Sprintf("move %d", n), func(w string) {
				writeFiles(t, w, map[string]string{"moving.md": strconv.Itoa(n)})
			})
			pushHist(t, work)
		})
	}

	for _, history := range []bool{false, true} {
		t.Run(fmt.Sprintf("head 0, history=%v: leftovers cleared, failure removes everything", history), func(t *testing.T) {
			bare := newImportBare(t)
			work := newHistWork(t, bare)
			commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
			pushHist(t, work)
			deps := newImportDeps(t, bare)
			ctx := context.Background()
			// A crashed import: a manifest and blob with no index row.
			cs, err := deps.Content(ctx, "g1")
			require.NoError(t, err)
			_, err = cs.Commit(ctx, "g1", []contentstore.Change{{Path: "stale.md", Content: []byte("stale")}}, "u1", "crash", false)
			require.NoError(t, err)
			require.NoError(t, deps.Store.DeleteRepoSnapshots(ctx, "g1"))

			restore := failTwice(t, work)
			_, err = api.ImportToNative(ctx, deps, "g1", api.ImportOpts{History: history})
			restore()
			require.ErrorContains(t, err, "kept moving")
			require.Equal(t, int64(0), snapshotHead(t, deps, "g1"))
			blobs, err := deps.Resolver.ContentStoreFor(ctx, "g1")
			require.NoError(t, err)
			for _, key := range []string{"snapshots/1.json", "snapshots/2.json"} {
				m, err := blobs.Read("g1", key)
				require.NoError(t, err)
				require.Nil(t, m, key)
			}

			res, err := api.ImportToNative(ctx, deps, "g1", api.ImportOpts{History: history})
			require.NoError(t, err)
			require.Equal(t, int64(res.Snapshots), snapshotHead(t, deps, "g1"))
			_, ok := importHead(t, deps, "g1").Find("stale.md")
			require.False(t, ok)
		})

		t.Run(fmt.Sprintf("head > 0, history=%v: existing snapshots are never deleted", history), func(t *testing.T) {
			bare := newImportBare(t)
			work := newHistWork(t, bare)
			commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
			commitHist(t, work, authorN(2), "c2", func(w string) { writeFiles(t, w, map[string]string{"b.md": "b"}) })
			pushHist(t, work)
			deps := newImportDeps(t, bare)
			ctx := context.Background()
			// A repo rolled back to git: it has its own native snapshots.
			cs, err := deps.Content(ctx, "g1")
			require.NoError(t, err)
			_, err = cs.Commit(ctx, "g1", []contentstore.Change{{Path: "old.md", Content: []byte("old")}}, "u2", "user edit 1", false)
			require.NoError(t, err)
			_, err = cs.Commit(ctx, "g1", []contentstore.Change{{Path: "a.md", Content: []byte("native a")}}, "u2", "user edit 2", false)
			require.NoError(t, err)

			restore := failTwice(t, work)
			_, err = api.ImportToNative(ctx, deps, "g1", api.ImportOpts{History: history})
			restore()
			require.ErrorContains(t, err, "kept moving")
			require.Equal(t, "git", repoBackend(t, deps, "g1"))
			afterFail := snapshotHead(t, deps, "g1")
			require.Greater(t, afterFail, int64(2), "the failed import's snapshots stay on top")
			require.Equal(t, "user edit 1", manifestAt(t, deps, "g1", 1).Message)
			require.Equal(t, "user edit 2", manifestAt(t, deps, "g1", 2).Message)
			data, _, err := cs.ReadFile(ctx, "g1", 2, "a.md")
			require.NoError(t, err)
			require.Equal(t, []byte("native a"), data)

			res, err := api.ImportToNative(ctx, deps, "g1", api.ImportOpts{History: history})
			require.NoError(t, err)
			require.Equal(t, "native", repoBackend(t, deps, "g1"))
			require.Equal(t, afterFail+int64(res.Snapshots), snapshotHead(t, deps, "g1"))
			require.Equal(t, "user edit 1", manifestAt(t, deps, "g1", 1).Message)
			requireHeadEqualsGit(t, deps, "g1", work, "HEAD")
			_, ok := importHead(t, deps, "g1").Find("old.md")
			require.False(t, ok, "a native-only file absent from git is deleted at the new head")
		})
	}
}

func TestMigrateNativeEndpoint_history(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	commitHist(t, work, authorN(1), "c1", func(w string) {
		writeFiles(t, w, map[string]string{"a.md": "a"})
		require.NoError(t, os.Symlink("a.md", filepath.Join(w, "l.md")))
	})
	commitHist(t, work, authorN(2), "c2", func(w string) {
		require.NoError(t, os.Remove(filepath.Join(w, "l.md")))
		writeFiles(t, w, map[string]string{"b.md": "b"})
	})
	commitHist(t, work, authorN(3), "c3", func(w string) { writeFiles(t, w, map[string]string{"c.md": "c"}) })
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	for _, body := range []string{`{"history":true,"max_commits":-1}`, `{"history":true,"max_commits":"x"}`, `{"history":true,"max_commits":1.5}`} {
		rr := migrateReq(t, deps, "admin", false, "g1", body)
		require.Equal(t, http.StatusBadRequest, rr.Code, body+": "+rr.Body.String())
	}
	require.Equal(t, "git", repoBackend(t, deps, "g1"))

	rr := migrateReq(t, deps, "admin", false, "g1", `{"history":true,"max_commits":3}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.ElementsMatch(t, []string{"snapshots", "files", "history_commits", "skipped_history_entries", "comment_files_normalized"}, keysOf(resp))
	require.JSONEq(t, `3`, string(resp["snapshots"]))
	require.JSONEq(t, `3`, string(resp["files"]))
	require.JSONEq(t, `3`, string(resp["history_commits"]))
	c1 := gitIn(t, work, "rev-parse", "--short=7", "HEAD~2")
	require.JSONEq(t, `{"total":1,"examples":["`+c1+`:l.md"]}`, string(resp["skipped_history_entries"]))

	// Nothing skipped: examples is an empty list, not null.
	bare2 := newImportBare(t)
	pushToBare(t, bare2, func(w string) { writeFiles(t, w, map[string]string{"a.md": "a"}) })
	deps2 := newImportDeps(t, bare2)
	rr = migrateReq(t, deps2, "admin", false, "g1", `{"history":true}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.JSONEq(t, `{"snapshots":1,"files":1,"history_commits":1,"comment_files_normalized":0,"skipped_history_entries":{"total":0,"examples":[]}}`, rr.Body.String())
}

func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
