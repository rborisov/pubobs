package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/model"
)

// One-time import of a git repo into native storage (spec §5.4). The repo
// stays on the git backend, and keeps serving reads from git, until the
// imported head has been verified against the remote; only then is
// content_backend flipped to native. The remote is only ever read.

// ImportOpts selects how a repo is imported.
type ImportOpts struct {
	// History replays the default branch's first-parent commits, one
	// snapshot per commit that changes the tree, instead of importing only
	// the head.
	History bool
	// MaxCommits caps a history import to the most recent commits: 0 means
	// importDefaultMaxCommits, larger values are clamped to
	// importMaxCommitsLimit, negative values are rejected.
	MaxCommits int
	// Actor is the user running the import; it authors the imported
	// snapshots when the repo has no owner.
	Actor string
}

// ImportResult describes a completed import.
type ImportResult struct {
	Snapshots int    // snapshots written by this import
	Files     int    // files in the imported head
	HeadSHA   string // remote commit the native head was verified against

	// CommentFilesNormalized counts the *-comments.md files whose records'
	// note_commit_sha was rewritten after the import (see normalizeComments).
	CommentFilesNormalized int

	// History mode only.
	HistoryCommits        int      // first-parent commits replayed (including no-op ones)
	SkippedHistoryEntries []string // "<short-sha>:<path>" examples, at most importSkippedExamples
	SkippedHistoryTotal   int      // unrepresentable historical entries skipped
}

var (
	errImportBadOpts      = errors.New("invalid import options")
	errImportRepoNotFound = errors.New("repo not found")
	errImportNotGit       = errors.New("repo already uses native storage")
	errImportLocked       = errors.New("repo is busy: a migration is already running, or syncs did not finish in time; try again")
	// errImportGit wraps a failed git operation. Its message is always
	// credential-redacted.
	errImportGit         = errors.New("git")
	errImportUnsupported = errors.New("repo cannot be imported")
	errImportHeadMoved   = errors.New("the remote branch kept moving during the import; try again when it is quiet")
	errImportVerify      = errors.New("import verification failed")
)

// importMaxAttempts is how many times the head is cloned and committed: once,
// plus one re-import if the remote moved meanwhile.
const importMaxAttempts = 2

// importTimeout bounds an import started from the endpoint.
const importTimeout = 30 * time.Minute

// importMessagePrefix starts the message of a head-only import's snapshot.
const importMessagePrefix = "Imported from "

const (
	// importDefaultMaxCommits is the history cap when none is requested.
	importDefaultMaxCommits = 500
	// importMaxCommitsLimit is the largest history cap a request may ask for.
	importMaxCommitsLimit = 5000
	// importSkippedExamples caps the skipped-entry examples in a result.
	importSkippedExamples = 50
)

var (
	// importLockWait bounds how long an import waits for in-flight syncs.
	importLockWait = 2 * time.Minute
	// importTempBase is the parent of the temporary clone ("" = os.TempDir()).
	// It is never the shared gitcache directory.
	importTempBase = ""
	// importAfterCommitHook, if set (tests only), runs after each attempt's
	// commit, while its clone still exists, and before any verification.
	importAfterCommitHook func(attempt int)
	// importBlobBatchHook, if set (tests only), runs before each
	// history-import blob read with the commit and the shas it reads.
	importBlobBatchHook func(commit string, shas []string)
	// importNormalizeHook, if set (tests only), runs with "before-commit"
	// and "after-commit" around the comment normalization snapshot.
	importNormalizeHook func(stage string)
)

// importToNative imports git repo repoID into native storage and flips it to
// the native backend. On any failure the repo stays on git.
//
// Cleanup rule: the snapshot head is read when the import starts (under the
// lock). If it is 0 the repo has no native history, so leftovers of a crashed
// import (content with no index row) are cleared first, and a failure
// (including a panic) removes everything this import wrote. If it is above 0
// (for example a repo that was rolled back to git) existing snapshots are
// never deleted: the import appends on top of them, and a failure leaves what
// it appended in place.
//
// Crash safety: the start head is persisted as repos.import_start_head before
// the first snapshot is written and cleared when the import ends (after the
// flip, or after the failure cleanup). A marker still set at the start of an
// import means the previous one died (process killed, container restarted).
// Marker 0: everything in the snapshot store came from that import, so it is
// all discarded and this import starts from head 0. Marker above 0: nothing
// is deleted (the repo has real native history); the marker is cleared and
// this import appends by the rule above, so a crash during such an import can
// leave its partial history appended below the new one.
func importToNative(ctx context.Context, deps *Deps, repoID string, opts ImportOpts) (ImportResult, error) {
	if opts.History {
		switch {
		case opts.MaxCommits < 0:
			return ImportResult{}, fmt.Errorf("%w: max_commits must not be negative", errImportBadOpts)
		case opts.MaxCommits == 0:
			opts.MaxCommits = importDefaultMaxCommits
		case opts.MaxCommits > importMaxCommitsLimit:
			opts.MaxCommits = importMaxCommitsLimit
		}
	}
	if _, err := loadGitRepoForImport(ctx, deps, repoID); err != nil {
		return ImportResult{}, err
	}
	if !migratingRepos.Acquire(repoID, importLockWait) {
		return ImportResult{}, errImportLocked
	}
	defer migratingRepos.Release(repoID)

	// Re-read under the lock: another import may have flipped it meanwhile.
	repo, err := loadGitRepoForImport(ctx, deps, repoID)
	if err != nil {
		return ImportResult{}, err
	}
	cs, err := nativeContent(ctx, deps, repoID)
	if err != nil {
		return ImportResult{}, err
	}
	if err := recoverUnfinishedImport(ctx, deps, cs, repoID); err != nil {
		return ImportResult{}, err
	}
	startHead, err := deps.Store.SnapshotHead(ctx, repoID)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read snapshot head: %w", err)
	}
	if startHead == 0 {
		// A crash mid-commit can leave a manifest and blobs with no row.
		if err := discardImportContent(ctx, deps, cs, repoID); err != nil {
			return ImportResult{}, err
		}
	}
	credJSON, err := decryptCreds(deps, repo.EncryptedCreds)
	if err != nil {
		return ImportResult{}, fmt.Errorf("decrypt repo credentials: %w", err)
	}

	if err := deps.Store.SetImportStartHead(ctx, repoID, &startHead); err != nil {
		return ImportResult{}, fmt.Errorf("record import start: %w", err)
	}
	succeeded := false
	// Deferred so that a panic (recovered by a migration job) cleans up too.
	defer func() {
		if !succeeded {
			cleanupFailedImport(context.WithoutCancel(ctx), deps, cs, repoID, startHead)
		}
	}()

	g := gitcache.NewGitRunner()
	if deps.Cache != nil {
		g = deps.Cache.Runner()
	}
	// The head-only snapshot and the comment normalization snapshot (both
	// modes) are authored by the repo owner, else the acting user.
	author, authorName := importAuthor(ctx, deps, repo, opts.Actor)
	run := importRun{deps: deps, g: g, cs: cs, repo: repo, credJSON: credJSON, startHead: startHead, author: author, authorName: authorName}
	var res ImportResult
	if opts.History {
		res, err = importHistory(ctx, run, opts.MaxCommits)
	} else {
		message := importMessagePrefix + gitcache.Redact(repo.RemoteURL)
		res, err = run.attempts(ctx, func(attempt int, _ string) (importAttemptOut, error) {
			return importHeadAttempt(ctx, g, cs, repo, credJSON, author, authorName, message, attempt)
		})
	}
	if err == nil {
		// Flips the backend and clears the import marker in one statement.
		err = deps.Store.SetContentBackend(ctx, repoID, contentBackendNative)
	}
	if err != nil {
		return ImportResult{}, err
	}
	succeeded = true
	// Reads now come from the content store; drop the git clone so nothing
	// can serve its stale copy.
	if deps.Cache != nil {
		if err := deps.Cache.Evict(repoID); err != nil {
			log.Printf("[pubobs] import %s: evict git clone after the flip: %v", repoID, err)
		}
	}
	return res, nil
}

// recoverUnfinishedImport handles a marker left by an import that died (see
// importToNative) and clears it.
func recoverUnfinishedImport(ctx context.Context, deps *Deps, cs *contentstore.Store, repoID string) error {
	marker, err := deps.Store.GetImportStartHead(ctx, repoID)
	if err != nil {
		return fmt.Errorf("read import marker: %w", err)
	}
	if marker == nil {
		return nil
	}
	if *marker == 0 {
		log.Printf("[pubobs] import %s: a previous import did not finish; discarding the snapshots it wrote", repoID)
		if err := discardImportContent(ctx, deps, cs, repoID); err != nil {
			return fmt.Errorf("discard unfinished import: %w", err)
		}
	} else {
		log.Printf("[pubobs] import %s: a previous import started at snapshot %d did not finish; snapshots are kept and this import appends on top", repoID, *marker)
	}
	if err := deps.Store.SetImportStartHead(ctx, repoID, nil); err != nil {
		return fmt.Errorf("clear import marker: %w", err)
	}
	return nil
}

// cleanupFailedImport undoes a failed import that started at startHead and
// clears the marker. With startHead 0 everything is discarded; the marker is
// kept if that fails, so the next import retries the discard. With startHead
// above 0 nothing is deleted.
func cleanupFailedImport(ctx context.Context, deps *Deps, cs *contentstore.Store, repoID string, startHead int64) {
	if startHead == 0 {
		if err := discardImportContent(ctx, deps, cs, repoID); err != nil {
			log.Printf("[pubobs] import %s: cleanup after failure: %v (the next import retries it)", repoID, err)
			return
		}
	} else {
		log.Printf("[pubobs] import %s failed; snapshots 1..%d existed before it and are kept, anything it appended stays on top", repoID, startHead)
	}
	if err := deps.Store.SetImportStartHead(ctx, repoID, nil); err != nil {
		log.Printf("[pubobs] import %s: clear import marker after failure: %v", repoID, err)
	}
}

// importAuthor returns the index author id and display name of the
// snapshots Pentaflake itself authors in an import: a head-only import's
// snapshot and, in both modes, the comment normalization snapshot. It is the
// repo owner, else the acting user.
func importAuthor(ctx context.Context, deps *Deps, repo *model.Repo, actor string) (author, authorName string) {
	author = actor
	if repo.OwnerUserID != nil && *repo.OwnerUserID != "" {
		author = *repo.OwnerUserID
	}
	if u, err := deps.Store.GetUserByID(ctx, author); err == nil && u != nil {
		authorName = u.Name
		if authorName == "" {
			authorName = u.Email
		}
	}
	return author, authorName
}

func loadGitRepoForImport(ctx context.Context, deps *Deps, repoID string) (*model.Repo, error) {
	repo, err := deps.Store.GetRepo(ctx, repoID)
	if err != nil {
		return nil, fmt.Errorf("repo lookup: %w", err)
	}
	if repo == nil {
		return nil, errImportRepoNotFound
	}
	if repo.ContentBackend == contentBackendNative {
		return nil, errImportNotGit
	}
	return repo, nil
}

// discardImportContent deletes all native content and snapshot rows of a
// repo that is still on git. Callers use it only when the import started
// from snapshot head 0 (see importToNative). It never runs against a native
// repo.
func discardImportContent(ctx context.Context, deps *Deps, cs *contentstore.Store, repoID string) error {
	repo, err := deps.Store.GetRepo(ctx, repoID)
	if err != nil {
		return fmt.Errorf("repo lookup: %w", err)
	}
	if repo == nil || repo.ContentBackend != "git" {
		return fmt.Errorf("refusing to discard snapshots of repo %s: not on the git backend", repoID)
	}
	if err := cs.DeleteRepo(ctx, repoID); err != nil {
		return fmt.Errorf("delete imported content: %w", err)
	}
	return deps.Store.DeleteRepoSnapshots(ctx, repoID)
}

// importRun is what one import's attempts share.
type importRun struct {
	deps       *Deps
	g          *gitcache.GitRunner
	cs         *contentstore.Store
	repo       *model.Repo
	credJSON   string
	startHead  int64
	author     string // index author of the comment normalization snapshot
	authorName string
}

// importAttemptOut is what one verified import attempt produced.
type importAttemptOut struct {
	headSHA, branch string
	// entries is the git head tree the native head was verified against.
	entries []gitcache.TreeEntry
	// normalized holds the *-comments.md files of the head whose records
	// need a new note_commit_sha, by path, as their rewritten bytes. It is
	// computed while the clone exists and committed only once the remote is
	// known not to have moved.
	normalized map[string][]byte
}

// importAttemptFunc runs one import attempt against a fresh clone. prevHead
// is the head the previous attempt imported ("" on the first attempt).
type importAttemptFunc func(attempt int, prevHead string) (importAttemptOut, error)

// attempts runs an attempt, re-checks the remote branch, re-runs once if it
// moved meanwhile, and, once the native head matches the remote head, writes
// the comment normalization snapshot (if any) and verifies it.
func (r importRun) attempts(ctx context.Context, run importAttemptFunc) (ImportResult, error) {
	prev := ""
	for attempt := 1; ; attempt++ {
		out, err := run(attempt, prev)
		if err != nil {
			return ImportResult{}, err
		}
		remoteHead, err := r.g.RemoteBranchHead(r.repo.RemoteURL, r.credJSON, out.branch)
		if err != nil {
			return ImportResult{}, importGitError("re-check remote head", err)
		}
		if remoteHead == out.headSHA {
			if err := commitNormalizedComments(ctx, r.cs, r.repo.ID, out.entries, out.normalized, r.author, r.authorName); err != nil {
				return ImportResult{}, err
			}
			seq, err := r.deps.Store.SnapshotHead(ctx, r.repo.ID)
			if err != nil {
				return ImportResult{}, err
			}
			return ImportResult{
				Snapshots:              int(seq - r.startHead),
				Files:                  len(out.entries),
				HeadSHA:                out.headSHA,
				CommentFilesNormalized: len(out.normalized),
			}, nil
		}
		if attempt >= importMaxAttempts {
			return ImportResult{}, errImportHeadMoved
		}
		log.Printf("[pubobs] import %s: remote %s moved during import (%s -> %s), re-importing", r.repo.ID, out.branch, out.headSHA, remoteHead)
		prev = out.headSHA
	}
}

// importTempPrefix names an import's temporary clone directory.
const importTempPrefix = "pubobs-import-"

// SweepStaleImportTemps removes the temporary clones of imports that died
// (process killed mid-import) from dir: directories named importTempPrefix*
// last modified more than maxAge ago. They hold plaintext content and, in
// .git/config, the credentialed remote URL. Only real directories directly
// under dir are removed: symlinks (and anything else not matching the
// prefix) are never followed or touched. A missing dir is not an error. It
// returns how many directories were removed. It is safe only because it runs
// at boot of the single server process, before any import can start: no
// matching directory can then belong to a live import. maxAge is an extra
// margin, not what makes it safe.
func SweepStaleImportTemps(dir string, maxAge time.Duration) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("sweep import temp dirs: %w", err)
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	var firstErr error
	for _, e := range entries {
		// DirEntry.Type comes from lstat: a symlink is never IsDir.
		if !strings.HasPrefix(e.Name(), importTempPrefix) || !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("sweep import temp dir %s: %w", e.Name(), err)
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

// newImportClone makes a fresh temp dir for a clone; the caller removes the
// returned tmp.
func newImportClone() (tmp, dir string, err error) {
	base := importTempBase
	if base == "" {
		base = os.TempDir()
	}
	tmp, err = os.MkdirTemp(base, importTempPrefix)
	if err != nil {
		return "", "", fmt.Errorf("create temp dir: %w", err)
	}
	return tmp, filepath.Join(tmp, "repo"), nil
}

// importHeadAttempt clones the remote into a fresh temp dir (removed before
// returning), commits every tracked file at its head as one snapshot (paths
// no longer at the head are deleted), and verifies the native head against
// git's blob SHAs.
func importHeadAttempt(ctx context.Context, g *gitcache.GitRunner, cs *contentstore.Store, repo *model.Repo, credJSON, author, authorName, message string, attempt int) (importAttemptOut, error) {
	headSHA, branch, entries, blobs, err := importHeadCommit(ctx, g, cs, repo, credJSON, author, authorName, message, attempt)
	if err != nil {
		return importAttemptOut{}, err
	}
	// A shallow clone cannot say which note version a record was written
	// against, so every recorded SHA becomes "" (unknown, never outdated).
	return importAttemptOut{
		headSHA: headSHA, branch: branch, entries: entries,
		normalized: normalizedComments(entries, blobs, nil),
	}, nil
}

// importHeadCommit is importHeadAttempt's clone, commit and verification. It
// also returns the head's tree and blobs.
func importHeadCommit(ctx context.Context, g *gitcache.GitRunner, cs *contentstore.Store, repo *model.Repo, credJSON, author, authorName, message string, attempt int) (headSHA, branch string, entries []gitcache.TreeEntry, blobs map[string][]byte, err error) {
	fail := func(err error) (string, string, []gitcache.TreeEntry, map[string][]byte, error) {
		return "", "", nil, nil, err
	}
	tmp, dir, err := newImportClone()
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(tmp)

	if err := g.Clone(dir, repo.RemoteURL, credJSON, repo.DefaultBranch); err != nil {
		return fail(importGitError("clone", err))
	}
	if headSHA, err = g.RevParseHEAD(dir); err != nil {
		return fail(fmt.Errorf("%w: the remote has no commits to import", errImportUnsupported))
	}
	if branch, err = g.CurrentBranch(dir); err != nil {
		return fail(importGitError("read cloned branch", err))
	}
	if branch != repo.DefaultBranch {
		log.Printf("[pubobs] import %s: cloned branch %q, not the configured default branch %q (Clone fell back to the remote's default)", repo.ID, branch, repo.DefaultBranch)
	}
	entries, err = g.LsTree(dir, headSHA)
	if err != nil {
		return fail(importGitError("list files", err))
	}
	if err := checkImportEntries(entries); err != nil {
		return fail(err)
	}
	shas := make([]string, 0, len(entries))
	seenSHA := map[string]bool{}
	for _, e := range entries {
		if !seenSHA[e.SHA] {
			seenSHA[e.SHA] = true
			shas = append(shas, e.SHA)
		}
	}
	blobs, err = g.ReadBlobs(dir, shas)
	if err != nil {
		return fail(importGitError("read files", err))
	}

	head, err := cs.Head(ctx, repo.ID)
	if err != nil {
		return fail(fmt.Errorf("read native head: %w", err))
	}
	inGit := make(map[string]bool, len(entries))
	changes := make([]contentstore.Change, 0, len(entries))
	for _, e := range entries {
		inGit[e.Path] = true
		changes = append(changes, contentstore.Change{Path: e.Path, Content: blobs[e.SHA]})
	}
	for _, f := range head.Files {
		if !inGit[f.Path] {
			changes = append(changes, contentstore.Change{Path: f.Path, Delete: true})
		}
	}
	if _, err := cs.Commit(ctx, repo.ID, changes, author, message, false, contentstore.WithAuthorName(authorName)); err != nil {
		return fail(fmt.Errorf("commit imported files: %w", err))
	}
	if importAfterCommitHook != nil {
		importAfterCommitHook(attempt)
	}
	if err := verifyImportedHead(ctx, cs, repo.ID, entries); err != nil {
		return fail(err)
	}
	return headSHA, branch, entries, blobs, nil
}

// checkImportEntries fails on any tree entry that cannot be stored faithfully
// as a native file, naming every offending path. Nothing is skipped.
func checkImportEntries(entries []gitcache.TreeEntry) error {
	var bad []string
	for _, e := range entries {
		if problem := importEntryProblem(e); problem != "" {
			bad = append(bad, fmt.Sprintf("%q (%s)", e.Path, problem))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: unsupported entries: %s", errImportUnsupported, strings.Join(bad, ", "))
	}
	return nil
}

// importEntryProblem says why a tree entry cannot be stored faithfully as a
// native file, or returns "" when it can.
func importEntryProblem(e gitcache.TreeEntry) string {
	switch {
	case e.Mode == "120000":
		return "symlink"
	case e.Type == "commit":
		return "submodule"
	case !e.IsRegularFile():
		return "unsupported mode " + e.Mode
	case !utf8.ValidString(e.Path) || !validRepoPath(e.Path) || !contentstore.ValidPath(e.Path):
		return "invalid path"
	}
	return ""
}

// verifyImportedHead checks that the native head holds exactly the git
// entries, each with git's blob SHA as its ver.
func verifyImportedHead(ctx context.Context, cs *contentstore.Store, repoID string, entries []gitcache.TreeEntry) error {
	head, err := cs.Head(ctx, repoID)
	if err != nil {
		return fmt.Errorf("read native head: %w", err)
	}
	if len(head.Files) != len(entries) {
		return fmt.Errorf("%w: native head has %d files, git has %d", errImportVerify, len(head.Files), len(entries))
	}
	var bad []string
	for _, e := range entries {
		f, ok := head.Find(e.Path)
		if !ok || f.Ver != e.SHA {
			bad = append(bad, fmt.Sprintf("%q", e.Path))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: files differ from git: %s", errImportVerify, strings.Join(bad, ", "))
	}
	return nil
}

// normalizeMessage is the message of the snapshot that rewrites comment
// records after an import.
const normalizeMessage = "Normalized comment records after import"

// normalizedComments returns the head's *-comments.md files whose records
// change under resolve, as path → rewritten bytes (nil when none change).
// Comments written under git record a git commit SHA as note_commit_sha,
// while native repos compare it with the note's blob SHA; resolve(notePath,
// sha) gives the replacement, and a nil resolve replaces every SHA with ""
// (unknown: never shown as outdated).
func normalizedComments(entries []gitcache.TreeEntry, blobs map[string][]byte, resolve func(notePath, sha string) string) map[string][]byte {
	var out map[string][]byte
	for _, e := range entries {
		if !strings.HasSuffix(e.Path, commentsSuffix) {
			continue
		}
		notePath := commentsNotePath(e.Path)
		orig := string(blobs[e.SHA])
		rewritten := gitcache.RewriteCommentSHAs(orig, func(sha string) string {
			if resolve == nil {
				return ""
			}
			return resolve(notePath, sha)
		})
		if rewritten != orig {
			if out == nil {
				out = map[string][]byte{}
			}
			out[e.Path] = []byte(rewritten)
		}
	}
	return out
}

const commentsSuffix = "-comments.md"

// commentsNotePath is the note a comments file belongs to:
// "dir/note-comments.md" → "dir/note.md".
func commentsNotePath(commentsPath string) string {
	return strings.TrimSuffix(commentsPath, commentsSuffix) + ".md"
}

// commitNormalizedComments writes normalized (see importAttemptOut) as one
// snapshot on top of the verified import, guarded by each file's imported
// ver, then verifies the whole head: the same files as git's head, every
// other file still at git's blob SHA, each rewritten file at the SHA of its
// expected bytes. Nothing is written when normalized is empty.
func commitNormalizedComments(ctx context.Context, cs *contentstore.Store, repoID string, entries []gitcache.TreeEntry, normalized map[string][]byte, author, authorName string) error {
	if len(normalized) == 0 {
		return nil
	}
	changes := make([]contentstore.Change, 0, len(normalized))
	for _, e := range entries {
		if c, ok := normalized[e.Path]; ok {
			changes = append(changes, contentstore.Change{Path: e.Path, Content: c, BaseVer: e.SHA})
		}
	}
	if len(changes) != len(normalized) {
		return fmt.Errorf("%w: normalized comment files are not all in the imported head", errImportVerify)
	}
	if importNormalizeHook != nil {
		importNormalizeHook("before-commit")
	}
	if _, err := cs.Commit(ctx, repoID, changes, author, normalizeMessage, true, contentstore.WithAuthorName(authorName)); err != nil {
		return fmt.Errorf("commit normalized comment records: %w", err)
	}
	if importNormalizeHook != nil {
		importNormalizeHook("after-commit")
	}
	head, err := cs.Head(ctx, repoID)
	if err != nil {
		return fmt.Errorf("read native head: %w", err)
	}
	if len(head.Files) != len(entries) {
		return fmt.Errorf("%w: after comment normalization the native head has %d files, git has %d", errImportVerify, len(head.Files), len(entries))
	}
	var bad []string
	for _, e := range entries {
		want := e.SHA
		if c, ok := normalized[e.Path]; ok {
			want = contentstore.GitBlobSHA(c)
		}
		if f, ok := head.Find(e.Path); !ok || f.Ver != want {
			bad = append(bad, fmt.Sprintf("%q", e.Path))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: files differ after comment normalization: %s", errImportVerify, strings.Join(bad, ", "))
	}
	return nil
}

// importGitError wraps a git failure with a credential-redacted message.
// The raw error is not wrapped: it can quote the authenticated remote URL.
func importGitError(op string, err error) error {
	return fmt.Errorf("%w: %s: %s", errImportGit, op, gitcache.Redact(err.Error()))
}

// handleAdminMigrateNative runs the one-time git → native import for a repo
// (repo admin or instance admin). It runs synchronously; a client that
// disconnects does not abort it. Body {"history": bool, "max_commits": n}
// (history mode: max_commits 0 = 500, clamped to 5000, negative = 400).
// Executable files (mode 100755) are imported
// as plain files: native storage keeps no file mode.
func handleAdminMigrateNative(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		id := chi.URLParam(r, "id")
		if !requireRepoManage(r.Context(), deps, claims, id, w) {
			return
		}
		var body struct {
			History    bool `json:"history"`
			MaxCommits int  `json:"max_commits"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if body.MaxCommits < 0 {
			writeError(w, http.StatusBadRequest, "max_commits must not be negative")
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), importTimeout)
		defer cancel()
		res, err := importToNative(ctx, deps, id, ImportOpts{History: body.History, MaxCommits: body.MaxCommits, Actor: claims.UserID})
		if err != nil {
			writeImportError(w, id, err)
			return
		}
		if !body.History {
			log.Printf("[pubobs] imported repo %s into native storage: %d file(s), %d snapshot(s), %d comment file(s) normalized, git head %s", id, res.Files, res.Snapshots, res.CommentFilesNormalized, res.HeadSHA)
			writeJSON(w, http.StatusOK, map[string]int{"snapshots": res.Snapshots, "files": res.Files, "comment_files_normalized": res.CommentFilesNormalized})
			return
		}
		log.Printf("[pubobs] imported repo %s into native storage with history: %d commit(s) replayed, %d snapshot(s), %d file(s), %d historical entr(ies) skipped, %d comment file(s) normalized, git head %s",
			id, res.HistoryCommits, res.Snapshots, res.Files, res.SkippedHistoryTotal, res.CommentFilesNormalized, res.HeadSHA)
		examples := res.SkippedHistoryEntries
		if examples == nil {
			examples = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"snapshots":                res.Snapshots,
			"files":                    res.Files,
			"history_commits":          res.HistoryCommits,
			"comment_files_normalized": res.CommentFilesNormalized,
			"skipped_history_entries": map[string]any{
				"total":    res.SkippedHistoryTotal,
				"examples": examples,
			},
		})
	}
}

func writeImportError(w http.ResponseWriter, repoID string, err error) {
	msg := gitcache.Redact(err.Error())
	switch {
	case errors.Is(err, errImportRepoNotFound):
		writeError(w, http.StatusNotFound, "repo not found")
	case errors.Is(err, errImportBadOpts):
		writeError(w, http.StatusBadRequest, msg)
	case errors.Is(err, errImportNotGit), errors.Is(err, errImportHeadMoved):
		writeError(w, http.StatusConflict, msg)
	case errors.Is(err, errImportLocked):
		writeError(w, http.StatusServiceUnavailable, msg)
	case errors.Is(err, errImportUnsupported):
		writeError(w, http.StatusUnprocessableEntity, msg)
	case errors.Is(err, errImportVerify):
		writeError(w, http.StatusInternalServerError, msg)
	case errors.Is(err, errImportGit):
		writeError(w, http.StatusBadGateway, "import failed: "+msg)
	default:
		// Content-store and DB errors can name bucket or endpoint details.
		log.Printf("[pubobs] import %s failed: %s", repoID, msg)
		writeError(w, http.StatusInternalServerError, "import failed")
	}
}
