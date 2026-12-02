package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/stretchr/testify/require"
)

const normalizeMsg = "Normalized comment records after import"

var cmtTS = time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)

// requireNormalizedHead checks the native head against git rev in work: every
// file not in want has git's bytes and blob SHA; each path in want holds
// exactly want's bytes with ver GitBlobSHA(want).
func requireNormalizedHead(t *testing.T, deps *api.Deps, id, work, rev string, want map[string]string) {
	t.Helper()
	out := gitIn(t, work, "ls-tree", "-r", "--full-tree", rev)
	gitVers := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		meta, path, _ := strings.Cut(line, "\t")
		gitVers[path] = strings.Fields(meta)[2]
	}
	m := importHead(t, deps, id)
	require.Len(t, m.Files, len(gitVers), "file count unchanged")
	for path, ver := range gitVers {
		f, ok := m.Find(path)
		require.True(t, ok, path)
		if c, rewritten := want[path]; rewritten {
			require.Equal(t, c, string(readHeadFile(t, deps, id, path)), path)
			require.Equal(t, contentstore.GitBlobSHA([]byte(c)), f.Ver, path)
			require.NotEqual(t, ver, f.Ver, path)
			continue
		}
		require.Equal(t, ver, f.Ver, path)
		require.Equal(t, gitIn(t, work, "cat-file", "blob", ver), strings.TrimSpace(string(readHeadFile(t, deps, id, path))), path)
	}
}

func TestImport_commentsHeadOnlyClearsSHAs(t *testing.T) {
	comments := "---\ntype: comments\nnote: notes/a.md\n---\n\nComments on [[notes/a]]\n\n" +
		"### Alice\n2025-05-06T07:08:09Z | alice@x.com | 1111111111111111111111111111111111111111\n\nfirst\n" +
		"### Bob\n2025-05-06T08:08:09Z | bob@x.com | \n\nno sha\n" +
		"### Carol | 2024-01-02T03:04:05Z | carol@x.com | 2222222222222222222222222222222222222222\nlegacy\n"
	crlf := strings.ReplaceAll("### D\n2025-05-06T07:08:09Z | d@x.com | 3333333333333333333333333333333333333333\n\nwin\n", "\n", "\r\n")
	files := map[string]string{
		"notes/a.md":          "# A\n",
		"notes/a-comments.md": comments,
		"b-comments.md":       crlf,
		"other.md":            "other",
		"img.png":             "\x89PNG\x00\xff",
	}
	bare := newImportBare(t)
	head := pushToBare(t, bare, func(w string) { writeFiles(t, w, files) })
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{Actor: "u2"})
	require.NoError(t, err)
	require.Equal(t, 2, res.Snapshots, "import + normalization")
	require.Equal(t, 2, res.CommentFilesNormalized)
	require.Equal(t, len(files), res.Files)
	require.Equal(t, head, res.HeadSHA)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))

	want := map[string]string{
		"notes/a-comments.md": "---\ntype: comments\nnote: notes/a.md\n---\n\nComments on [[notes/a]]\n\n" +
			"### Alice\n2025-05-06T07:08:09Z | alice@x.com\n\nfirst\n" +
			"### Bob\n2025-05-06T08:08:09Z | bob@x.com | \n\nno sha\n" +
			"### Carol | 2024-01-02T03:04:05Z | carol@x.com\nlegacy\n",
		"b-comments.md": "### D\r\n2025-05-06T07:08:09Z | d@x.com\r\n\r\nwin\r\n",
	}
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", bare, ".")
	requireNormalizedHead(t, deps, "g1", work, "HEAD", want)
	for p := range want {
		for _, c := range gitcache.ParseComments(string(readHeadFile(t, deps, "g1", p))) {
			require.Equal(t, "", c.NoteCommitSHA, p)
		}
	}
	for p, c := range files {
		if _, ok := want[p]; !ok {
			require.Equal(t, []byte(c), readHeadFile(t, deps, "g1", p), p)
		}
	}

	rows := snapshotRows(t, deps, "g1")
	require.Len(t, rows, 2)
	require.Equal(t, normalizeMsg, rows[1].Msg)
	require.Equal(t, rows[0].Author, rows[1].Author, "same author as the import snapshot")
	require.Equal(t, "u1", rows[1].Author)
	require.Equal(t, "Alice", manifestAt(t, deps, "g1", 2).Author)
}

// commentRecord is a current-layout record (FormatComment's output).
func commentRecord(name, sha, body string, ts time.Time) string {
	return gitcache.FormatComment(name, strings.ToLower(name)+"@x.com", body, sha, ts)
}

func TestImport_commentsHistoryResolvesToNoteBlobAtThatCommit(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	c1 := commitHist(t, work, authorN(1), "v1", func(w string) { writeFiles(t, w, map[string]string{"n.md": "# v1\n"}) })
	oldRec := commentRecord("Old", c1, "on v1", cmtTS)
	commitHist(t, work, authorN(2), "comment", func(w string) {
		writeFiles(t, w, map[string]string{"n-comments.md": oldRec})
	})
	commitHist(t, work, authorN(3), "v2", func(w string) { writeFiles(t, w, map[string]string{"n.md": "# v2\n"}) })
	c4 := commitHist(t, work, authorN(4), "v3", func(w string) { writeFiles(t, w, map[string]string{"n.md": "# v3\n"}) })
	newRec := commentRecord("New", c4, "on v3", cmtTS.Add(time.Hour))
	commitHist(t, work, authorN(5), "comment 2", func(w string) {
		writeFiles(t, w, map[string]string{"n-comments.md": oldRec + newRec})
	})
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 6, res.Snapshots, "5 commits + normalization")
	require.Equal(t, 1, res.CommentFilesNormalized)
	require.Equal(t, 5, res.HistoryCommits)

	v1, v3 := gitHashObject(t, "# v1\n"), gitHashObject(t, "# v3\n")
	want := commentRecord("Old", v1, "on v1", cmtTS) + commentRecord("New", v3, "on v3", cmtTS.Add(time.Hour))
	requireNormalizedHead(t, deps, "g1", work, "HEAD", map[string]string{"n-comments.md": want})
	rows := snapshotRows(t, deps, "g1")
	require.Equal(t, normalizeMsg, rows[len(rows)-1].Msg)
	require.Equal(t, "u1", rows[len(rows)-1].Author)

	// The real native list handler: the comment on v1 is outdated, the one
	// on the current version is not.
	ctx := context.Background()
	note, err := deps.Store.UpsertNote(ctx, "g1", "n.md")
	require.NoError(t, err)
	require.NoError(t, deps.Store.UpsertSnapshotSeq(ctx, note.ID, "", "{}", "u2", snapshotHead(t, deps, "g1")))
	rr := nativeReq(t, deps, "u2", "GET", "/api/repos/g1/notes/n.md/comments", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.Len(t, out, 2)
	require.Equal(t, "on v1", out[0]["body"])
	require.Equal(t, true, out[0]["is_outdated"])
	require.Equal(t, "on v3", out[1]["body"])
	require.Equal(t, false, out[1]["is_outdated"])
}

func TestImport_commentsUnresolvableSHAEmpties(t *testing.T) {
	bare := newImportBare(t)
	work := newHistWork(t, bare)
	c1 := commitHist(t, work, authorN(1), "no note yet", func(w string) { writeFiles(t, w, map[string]string{"other.md": "o"}) })
	c2 := commitHist(t, work, authorN(2), "note", func(w string) { writeFiles(t, w, map[string]string{"n.md": "# n\n"}) })
	blob := gitIn(t, work, "rev-parse", c2+":n.md")
	tree := gitIn(t, work, "rev-parse", c2+"^{tree}")
	recs := []string{
		commentRecord("Missing", "9999999999999999999999999999999999999999", "not in the clone", cmtTS),
		commentRecord("Absent", c1, "note absent at that commit", cmtTS),
		commentRecord("Ref", "HEAD", "not a sha", cmtTS),
		commentRecord("Short", c2[:12], "abbreviated", cmtTS),
		commentRecord("Blob", blob, "a blob id", cmtTS),
		commentRecord("Tree", tree, "a tree id", cmtTS),
		commentRecord("Ok", c2, "resolvable", cmtTS),
	}
	commitHist(t, work, authorN(3), "comments", func(w string) {
		writeFiles(t, w, map[string]string{"n-comments.md": strings.Join(recs, "")})
	})
	pushHist(t, work)
	deps := newImportDeps(t, bare)

	res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
	require.NoError(t, err)
	require.Equal(t, 1, res.CommentFilesNormalized)
	got := gitcache.ParseComments(string(readHeadFile(t, deps, "g1", "n-comments.md")))
	require.Len(t, got, len(recs))
	for _, c := range got[:len(got)-1] {
		require.Equal(t, "", c.NoteCommitSHA, c.AuthorName)
	}
	require.Equal(t, blob, got[len(got)-1].NoteCommitSHA)
	require.Equal(t, "native", repoBackend(t, deps, "g1"))
}

func TestImport_noCommentsNoExtraSnapshot(t *testing.T) {
	for _, history := range []bool{false, true} {
		for name, files := range map[string]map[string]string{
			"no comments files": {"a.md": "a", "b.png": "\x00"},
			"only empty shas":   {"a.md": "a", "a-comments.md": commentRecord("X", "", "old style", cmtTS) + "### L | 2024-01-02T03:04:05Z | l@x.com\nlegacy\n"},
		} {
			t.Run(fmt.Sprintf("%s history=%v", name, history), func(t *testing.T) {
				bare := newImportBare(t)
				pushToBare(t, bare, func(w string) { writeFiles(t, w, files) })
				deps := newImportDeps(t, bare)
				res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: history})
				require.NoError(t, err)
				require.Equal(t, 1, res.Snapshots)
				require.Equal(t, 0, res.CommentFilesNormalized)
				for p, c := range files {
					require.Equal(t, []byte(c), readHeadFile(t, deps, "g1", p), p)
				}
				require.Equal(t, "native", repoBackend(t, deps, "g1"))
			})
		}
	}
}

func TestImport_commentNormalizationRedoAfterHeadMoved(t *testing.T) {
	t.Run("head only", func(t *testing.T) {
		bare := newImportBare(t)
		recA := commentRecord("A", "1111111111111111111111111111111111111111", "a", cmtTS)
		pushToBare(t, bare, func(w string) {
			writeFiles(t, w, map[string]string{"n.md": "n", "n-comments.md": recA})
		})
		deps := newImportDeps(t, bare)
		recB := commentRecord("B", "2222222222222222222222222222222222222222", "b", cmtTS)
		recC := commentRecord("C", "3333333333333333333333333333333333333333", "c", cmtTS)
		defer api.SetImportAfterCommitHook(func(attempt int) {
			if attempt == 1 {
				// Normalization has not run yet: the first attempt's head is
				// git's bytes.
				require.Equal(t, []byte(recA), readHeadFile(t, deps, "g1", "n-comments.md"))
				pushToBare(t, bare, func(w string) {
					writeFiles(t, w, map[string]string{"n-comments.md": recA + recB, "m.md": "m", "m-comments.md": recC})
				})
			}
		})()

		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{})
		require.NoError(t, err)
		require.Equal(t, 3, res.Snapshots, "two attempts + one normalization")
		require.Equal(t, 2, res.CommentFilesNormalized)
		work := t.TempDir()
		gitIn(t, work, "clone", "-q", bare, ".")
		requireNormalizedHead(t, deps, "g1", work, "HEAD", map[string]string{
			"n-comments.md": "### A\n2025-05-06T07:08:09Z | a@x.com\n\na\n### B\n2025-05-06T07:08:09Z | b@x.com\n\nb\n",
			"m-comments.md": "### C\n2025-05-06T07:08:09Z | c@x.com\n\nc\n",
		})
		rows := snapshotRows(t, deps, "g1")
		require.Len(t, rows, 3)
		require.Equal(t, normalizeMsg, rows[2].Msg)
		require.NotEqual(t, normalizeMsg, rows[0].Msg)
	})

	t.Run("history fast-forward", func(t *testing.T) {
		bare := newImportBare(t)
		work := newHistWork(t, bare)
		c1 := commitHist(t, work, authorN(1), "c1", func(w string) { writeFiles(t, w, map[string]string{"n.md": "v1"}) })
		rec1 := commentRecord("A", c1, "a", cmtTS)
		commitHist(t, work, authorN(2), "c2", func(w string) { writeFiles(t, w, map[string]string{"n-comments.md": rec1}) })
		pushHist(t, work)
		deps := newImportDeps(t, bare)
		var c3 string
		defer api.SetImportAfterCommitHook(func(attempt int) {
			if attempt == 1 {
				c3 = commitHist(t, work, authorN(3), "c3", func(w string) { writeFiles(t, w, map[string]string{"n.md": "v2"}) })
				rec2 := commentRecord("B", c3, "b", cmtTS)
				commitHist(t, work, authorN(4), "c4", func(w string) { writeFiles(t, w, map[string]string{"n-comments.md": rec1 + rec2}) })
				pushHist(t, work)
			}
		})()

		res, err := api.ImportToNative(context.Background(), deps, "g1", api.ImportOpts{History: true})
		require.NoError(t, err)
		require.Equal(t, 5, res.Snapshots, "c1..c4 + normalization")
		require.Equal(t, 1, res.CommentFilesNormalized)
		requireNormalizedHead(t, deps, "g1", work, "HEAD", map[string]string{
			"n-comments.md": commentRecord("A", gitHashObject(t, "v1"), "a", cmtTS) + commentRecord("B", gitHashObject(t, "v2"), "b", cmtTS),
		})
		var msgs []string
		for _, r := range snapshotRows(t, deps, "g1") {
			msgs = append(msgs, r.Msg)
		}
		require.Equal(t, []string{"c1", "c2", "c3", "c4", normalizeMsg}, msgs)
	})
}
