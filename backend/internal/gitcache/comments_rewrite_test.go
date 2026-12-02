package gitcache

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var rwTS = time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)

// rwFixture mixes every record shape ParseComments reads: a frontmatter
// preamble, current-layout records with and without a sha, a legacy
// single-line record with a sha, a legacy record without one, and a body
// with neutralized delimiters and pipes.
func rwFixture() string {
	return commentsFileHeader("dir/note.md") +
		FormatComment("Alice", "alice@x.com", "first | body\nwith ### hash", "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", rwTS) +
		FormatComment("Bob", "bob@x.com", "no sha here", "", rwTS.Add(time.Hour)) +
		"### Carol | 2024-01-02T03:04:05Z | carol@x.com | c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3\nlegacy body\n" +
		"### Dan | 2024-01-02T03:04:06Z | dan@x.com\nlegacy, no sha\n" +
		FormatComment("Eve", "eve@x.com", "### starts like a header", "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", rwTS.Add(2*time.Hour))
}

// mapSHA maps the fixture's commit shas to blob shas (idempotent: blob shas
// map to themselves) and anything else to "".
func mapSHA(sha string) string {
	switch sha {
	case "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1":
		return "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1"
	case "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3":
		return "b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3"
	case "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1", "b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3":
		return sha
	}
	return ""
}

func TestRewriteCommentSHAs_identity(t *testing.T) {
	for name, content := range map[string]string{
		"fixture": rwFixture(),
		"crlf":    strings.ReplaceAll(rwFixture(), "\n", "\r\n"),
		"empty":   "",
		"garbage": "no records at all\n### \n###x\n### name\nnot a timestamp | a | b\n",
	} {
		calls := 0
		got := RewriteCommentSHAs(content, func(s string) string { calls++; return s })
		require.Equal(t, content, got, name)
	}
}

func TestRewriteCommentSHAs_onlyShaFieldsChange(t *testing.T) {
	in := rwFixture()
	got := RewriteCommentSHAs(in, mapSHA)
	want := strings.NewReplacer(
		"c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1",
		"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3", "b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3",
	).Replace(in)
	require.Equal(t, want, got)
}

func TestRewriteCommentSHAs_roundTripsThroughParseComments(t *testing.T) {
	for _, resolve := range []func(string) string{mapSHA, func(string) string { return "" }} {
		in := rwFixture()
		before := ParseComments(in)
		after := ParseComments(RewriteCommentSHAs(in, resolve))
		require.Len(t, after, len(before))
		for i := range before {
			want := before[i]
			if want.NoteCommitSHA != "" {
				want.NoteCommitSHA = resolve(want.NoteCommitSHA)
			}
			require.Equal(t, want, after[i], "record %d", i)
		}
	}
}

func TestRewriteCommentSHAs_emptiedRecordKeepsEmail(t *testing.T) {
	in := FormatComment("A", "a@x.com", "b", "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", rwTS) +
		"### L | 2024-01-02T03:04:05Z | l@x.com | c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3\nbody\n"
	got := RewriteCommentSHAs(in, func(string) string { return "" })
	require.Equal(t, "### A\n2025-03-04T05:06:07Z | a@x.com\n\nb\n### L | 2024-01-02T03:04:05Z | l@x.com\nbody\n", got)
	p := ParseComments(got)
	require.Equal(t, "a@x.com", p[0].AuthorEmail)
	require.Equal(t, "", p[0].NoteCommitSHA)
	require.Equal(t, "l@x.com", p[1].AuthorEmail)
	require.Equal(t, "", p[1].NoteCommitSHA)
}

func TestRewriteCommentSHAs_idempotent(t *testing.T) {
	for _, in := range []string{rwFixture(), strings.ReplaceAll(rwFixture(), "\n", "\r\n")} {
		once := RewriteCommentSHAs(in, mapSHA)
		require.Equal(t, once, RewriteCommentSHAs(once, mapSHA))
		empty := func(string) string { return "" }
		e1 := RewriteCommentSHAs(in, empty)
		require.Equal(t, e1, RewriteCommentSHAs(e1, empty))
	}
}

func TestRewriteCommentSHAs_crlfPreserved(t *testing.T) {
	in := strings.ReplaceAll(rwFixture(), "\n", "\r\n")
	got := RewriteCommentSHAs(in, mapSHA)
	want := strings.NewReplacer(
		"c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1",
		"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3", "b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3",
	).Replace(in)
	require.Equal(t, want, got)
	require.Equal(t, strings.Count(in, "\r\n"), strings.Count(got, "\r\n"))
	// Emptying keeps the CR that ends each metadata line.
	e := RewriteCommentSHAs(in, func(string) string { return "" })
	require.Contains(t, e, "| alice@x.com\r\n")
	require.Contains(t, e, "| carol@x.com\r\n")
	require.Equal(t, strings.Count(in, "\r\n"), strings.Count(e, "\r\n"))
	before, after := ParseComments(in), ParseComments(e)
	require.Len(t, after, len(before))
	for i := range before {
		require.Equal(t, before[i].AuthorEmail, after[i].AuthorEmail)
		require.Equal(t, "", after[i].NoteCommitSHA)
	}
}

func TestRewriteCommentSHAs_multipleRecordsResolvedIndividually(t *testing.T) {
	in := FormatComment("A", "a@x", "1", "s1", rwTS) + FormatComment("B", "b@x", "2", "s2", rwTS) + FormatComment("C", "c@x", "3", "s1", rwTS)
	var seen []string
	got := RewriteCommentSHAs(in, func(s string) string { seen = append(seen, s); return "R" + s })
	require.Equal(t, []string{"s1", "s2", "s1"}, seen)
	p := ParseComments(got)
	require.Equal(t, []string{"Rs1", "Rs2", "Rs1"}, []string{p[0].NoteCommitSHA, p[1].NoteCommitSHA, p[2].NoteCommitSHA})
}

func TestRewriteCommentSHAs_emptyShaRecordUntouchedAndNotResolved(t *testing.T) {
	in := FormatComment("Bob", "bob@x.com", "no sha", "", rwTS)
	got := RewriteCommentSHAs(in, func(s string) string {
		t.Fatalf("resolve called for %q", s)
		return "x"
	})
	require.Equal(t, in, got)
}

func TestRewriteCommentSHAs_garbagePreambleUntouched(t *testing.T) {
	pre := "random preamble | 2024-01-02T03:04:05Z | x | deadbeef\nmore ### not a record\n\n"
	in := pre + FormatComment("A", "a@x", "b", "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", rwTS)
	got := RewriteCommentSHAs(in, func(string) string { return "" })
	require.True(t, strings.HasPrefix(got, pre))
	require.Equal(t, pre+"### A\n2025-03-04T05:06:07Z | a@x\n\nb\n", got)
}

// FuzzRewriteCommentSHAs checks the properties on arbitrary input: identity
// is a no-op, and any rewrite parses back to the same records with only the
// SHA changed.
func FuzzRewriteCommentSHAs(f *testing.F) {
	f.Add(rwFixture())
	f.Add(strings.ReplaceAll(rwFixture(), "\n", "\r\n"))
	f.Add("### a\n2024-01-02T03:04:05Z | e |  x \n\nb")
	f.Add("\n\r\n### a | 2024-01-02T03:04:05Z | e | s | t\nbody")
	f.Fuzz(func(t *testing.T, in string) {
		require.Equal(t, in, RewriteCommentSHAs(in, func(s string) string { return s }))
		before := ParseComments(in)
		for n, resolve := range []func(string) string{
			func(string) string { return "" },
			func(s string) string { return "R" + s },
		} {
			after := ParseComments(RewriteCommentSHAs(in, resolve))
			require.Len(t, after, len(before))
			for i := range before {
				want := before[i]
				if want.NoteCommitSHA != "" {
					want.NoteCommitSHA = strings.TrimSpace(sanitizeHeaderField(resolve(want.NoteCommitSHA)))
				}
				if n == 0 && after[i] == before[i] {
					continue // a record that cannot lose its SHA is kept as is
				}
				require.Equal(t, want, after[i], "record %d of %q", i, in)
			}
		}
	})
}
