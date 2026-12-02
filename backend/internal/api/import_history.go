package api

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/model"
)

// History mode of the git → native import (spec §5.4): the default branch's
// first-parent commits are replayed oldest first, one snapshot per commit
// that changes the tree. Merge commits collapse into their first-parent chain
// (their tree is taken as is); commits only on other branches are not
// imported.

// importHistoryStats accumulates over the attempts of one history import.
type importHistoryStats struct {
	commits  int
	skipped  int
	examples []string
	seen     map[string]bool // path + NUL + object sha already counted
}

// skip records an unrepresentable historical entry. Each distinct
// (path, object) is counted once, at the first commit it appears in, so an
// entry that stays in the tree for many commits is not reported per commit.
func (s *importHistoryStats) skip(commit string, e gitcache.TreeEntry) {
	key := e.Path + "\x00" + e.SHA
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	s.skipped++
	if len(s.examples) < importSkippedExamples {
		s.examples = append(s.examples, shortSHA(commit)+":"+e.Path)
	}
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// importHistory replays the most recent maxCommits first-parent commits and
// verifies the native head against the remote head like a head-only import.
//
// Re-import when the remote moved: the second attempt clones again and, if
// the commit the first attempt imported is still on the new first-parent
// chain (within the cap), replays only the commits after it on top of what
// is already written. Otherwise (history rewritten, or the old head fell out
// of the cap) it appends one snapshot holding the new head's tree, authored
// as the new head commit. Either way the head is verified exactly as before.
func importHistory(ctx context.Context, run importRun, maxCommits int) (ImportResult, error) {
	stats := &importHistoryStats{seen: map[string]bool{}}
	res, err := run.attempts(ctx, func(attempt int, prevHead string) (importAttemptOut, error) {
		return importHistoryAttempt(ctx, run.g, run.cs, run.repo, run.credJSON, maxCommits, attempt, prevHead, stats)
	})
	if err != nil {
		return ImportResult{}, err
	}
	res.HistoryCommits = stats.commits
	res.SkippedHistoryTotal = stats.skipped
	res.SkippedHistoryEntries = append([]string{}, stats.examples...)
	return res, nil
}

func importHistoryAttempt(ctx context.Context, g *gitcache.GitRunner, cs *contentstore.Store, repo *model.Repo, credJSON string, maxCommits, attempt int, prevHead string, stats *importHistoryStats) (importAttemptOut, error) {
	fail := func(err error) (importAttemptOut, error) { return importAttemptOut{}, err }
	tmp, dir, err := newImportClone()
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(tmp)

	if err := g.CloneFull(dir, repo.RemoteURL, credJSON, repo.DefaultBranch); err != nil {
		return fail(importGitError("clone", err))
	}
	headSHA, err := g.RevParseHEAD(dir)
	if err != nil {
		return fail(fmt.Errorf("%w: the remote has no commits to import", errImportUnsupported))
	}
	branch, err := g.CurrentBranch(dir)
	if err != nil {
		return fail(importGitError("read cloned branch", err))
	}
	if branch != repo.DefaultBranch {
		log.Printf("[pubobs] import %s: cloned branch %q, not the configured default branch %q (Clone fell back to the remote's default)", repo.ID, branch, repo.DefaultBranch)
	}
	// The head is strict, as in a head-only import, and is checked before
	// anything is written.
	headEntries, err := g.LsTree(dir, headSHA)
	if err != nil {
		return fail(importGitError("list files", err))
	}
	if err := checkImportEntries(headEntries); err != nil {
		return fail(err)
	}
	commits, err := g.FirstParentLog(dir, headSHA, maxCommits)
	if err != nil {
		return fail(importGitError("list commits", err))
	}
	if len(commits) == 0 || commits[len(commits)-1].SHA != headSHA {
		return fail(fmt.Errorf("%w: commit list does not end at the head %s", errImportVerify, headSHA))
	}
	if prevHead != "" {
		idx := -1
		for i, c := range commits {
			if c.SHA == prevHead {
				idx = i
				break
			}
		}
		if idx >= 0 {
			commits = commits[idx+1:]
		} else {
			log.Printf("[pubobs] import %s: previously imported %s is not on the new first-parent chain; appending the new head %s only", repo.ID, prevHead, headSHA)
			commits = commits[len(commits)-1:]
		}
	}

	// prev maps path → blob sha of the tree written last. It starts from the
	// native head, whose vers are git blob SHAs, so the first replayed commit
	// carries its full tree (and deletes anything else already there).
	head, err := cs.Head(ctx, repo.ID)
	if err != nil {
		return fail(fmt.Errorf("read native head: %w", err))
	}
	prev := make(map[string]string, len(head.Files))
	for _, f := range head.Files {
		prev[f.Path] = f.Ver
	}
	for _, c := range commits {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		entries := headEntries
		if c.SHA != headSHA {
			all, err := g.LsTree(dir, c.SHA)
			if err != nil {
				return fail(importGitError("list files of "+shortSHA(c.SHA), err))
			}
			entries = all[:0]
			for _, e := range all {
				if importEntryProblem(e) != "" {
					stats.skip(c.SHA, e)
					continue
				}
				entries = append(entries, e)
			}
		}
		stats.commits++
		if prev, err = replayImportCommit(ctx, g, cs, repo.ID, dir, c, prev, entries); err != nil {
			return fail(err)
		}
	}
	if importAfterCommitHook != nil {
		importAfterCommitHook(attempt)
	}
	if err := verifyImportedHead(ctx, cs, repo.ID, headEntries); err != nil {
		return fail(err)
	}
	normalized, err := historyNormalizedComments(g, dir, headEntries)
	if err != nil {
		return fail(err)
	}
	return importAttemptOut{headSHA: headSHA, branch: branch, entries: headEntries, normalized: normalized}, nil
}

// historyNormalizedComments rewrites each record of the head's comments files
// to the blob SHA its note had at the recorded commit, read from the full
// clone in dir. A record whose commit is not in the clone, or whose note is
// absent at that commit, gets "" (unknown: never shown as outdated).
func historyNormalizedComments(g *gitcache.GitRunner, dir string, entries []gitcache.TreeEntry) (map[string][]byte, error) {
	var shas []string
	for _, e := range entries {
		if strings.HasSuffix(e.Path, commentsSuffix) {
			shas = append(shas, e.SHA)
		}
	}
	if len(shas) == 0 {
		return nil, nil
	}
	blobs, err := g.ReadBlobs(dir, shas)
	if err != nil {
		return nil, importGitError("read comment files", err)
	}
	var queries []gitcache.PathAt
	for _, e := range entries {
		if !strings.HasSuffix(e.Path, commentsSuffix) {
			continue
		}
		notePath := commentsNotePath(e.Path)
		for _, c := range gitcache.ParseComments(string(blobs[e.SHA])) {
			if c.NoteCommitSHA != "" {
				queries = append(queries, gitcache.PathAt{Commit: c.NoteCommitSHA, Path: notePath})
			}
		}
	}
	resolved, err := g.PathBlobsAt(dir, queries)
	if err != nil {
		return nil, importGitError("resolve comment note versions", err)
	}
	return normalizedComments(entries, blobs, func(notePath, sha string) string {
		return resolved[gitcache.PathAt{Commit: sha, Path: notePath}]
	}), nil
}

// replayImportCommit writes commit c's tree (entries) as one snapshot, given
// prev, the tree written before it. Only blobs that are new or changed are
// read, in one batch; a tree equal to prev writes nothing. It returns the
// tree now written.
func replayImportCommit(ctx context.Context, g *gitcache.GitRunner, cs *contentstore.Store, repoID, dir string, c gitcache.CommitInfo, prev map[string]string, entries []gitcache.TreeEntry) (map[string]string, error) {
	cur := make(map[string]string, len(entries))
	var need []string
	needSeen := map[string]bool{}
	for _, e := range entries {
		cur[e.Path] = e.SHA
		if prev[e.Path] != e.SHA && !needSeen[e.SHA] {
			needSeen[e.SHA] = true
			need = append(need, e.SHA)
		}
	}
	var changes []contentstore.Change
	for p := range prev {
		if _, ok := cur[p]; !ok {
			changes = append(changes, contentstore.Change{Path: p, Delete: true})
		}
	}
	if len(need) == 0 && len(changes) == 0 {
		return cur, nil // same tree: no snapshot
	}
	if importBlobBatchHook != nil && len(need) > 0 {
		importBlobBatchHook(c.SHA, need)
	}
	blobs, err := g.ReadBlobs(dir, need)
	if err != nil {
		return nil, importGitError("read files of "+shortSHA(c.SHA), err)
	}
	for _, e := range entries {
		if prev[e.Path] != e.SHA {
			changes = append(changes, contentstore.Change{Path: e.Path, Content: blobs[e.SHA]})
		}
	}
	message := strings.ToValidUTF8(c.Subject, "�")
	if message == "" {
		message = "Imported commit " + shortSHA(c.SHA)
	}
	author := "git:" + strings.ToLower(c.AuthorEmail)
	if _, err := cs.Commit(ctx, repoID, changes, author, message, false,
		contentstore.WithTime(c.AuthorTime), contentstore.WithAuthorName(strings.ToValidUTF8(c.AuthorName, "�"))); err != nil {
		return nil, fmt.Errorf("commit imported %s: %w", shortSHA(c.SHA), err)
	}
	return cur, nil
}
