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
)

// importToNative imports git repo repoID into native storage and flips it to
// the native backend. On any failure the repo stays on git.
//
// Cleanup rule: the snapshot head is read when the import starts (under the
// lock). If it is 0 the repo has no native history, so leftovers of a crashed
// import (content with no index row) are cleared first, and a failure removes
// everything this import wrote. If it is above 0 (for example a repo that was
// rolled back to git) existing snapshots are never deleted: the import appends
// on top of them, and a failure leaves what it appended in place.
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

	g := gitcache.NewGitRunner()
	if deps.Cache != nil {
		g = deps.Cache.Runner()
	}
	var res ImportResult
	if opts.History {
		res, err = importHistory(ctx, deps, g, cs, repo, credJSON, opts.MaxCommits, startHead)
	} else {
		author, authorName := importAuthor(ctx, deps, repo, opts.Actor)
		message := importMessagePrefix + gitcache.Redact(repo.RemoteURL)
		res, err = runImportAttempts(ctx, deps, g, repo, credJSON, startHead, func(attempt int, _ string) (string, string, int, error) {
			return importHeadAttempt(ctx, g, cs, repo, credJSON, author, authorName, message, attempt)
		})
	}
	if err == nil {
		err = deps.Store.SetContentBackend(ctx, repoID, contentBackendNative)
	}
	if err != nil {
		if startHead == 0 {
			// Cleanup must run even when the request context is gone.
			if cerr := discardImportContent(context.WithoutCancel(ctx), deps, cs, repoID); cerr != nil {
				log.Printf("[pubobs] import %s: cleanup after failure: %v", repoID, cerr)
			}
		} else {
			log.Printf("[pubobs] import %s failed; snapshots 1..%d existed before it and are kept, anything it appended stays on top", repoID, startHead)
		}
		return ImportResult{}, err
	}
	return res, nil
}

// importAuthor returns the index author id and display name of a head-only
// import's snapshot: the repo owner, else the acting user.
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

// importAttemptFunc runs one import attempt against a fresh clone and returns
// the commit it imported. prevHead is the head the previous attempt imported
// ("" on the first attempt).
type importAttemptFunc func(attempt int, prevHead string) (headSHA, branch string, files int, err error)

// runImportAttempts runs an attempt, re-checks the remote branch, re-runs
// once if it moved meanwhile, and returns once the native head matches the
// remote head.
func runImportAttempts(ctx context.Context, deps *Deps, g *gitcache.GitRunner, repo *model.Repo, credJSON string, startHead int64, run importAttemptFunc) (ImportResult, error) {
	prev := ""
	for attempt := 1; ; attempt++ {
		headSHA, branch, files, err := run(attempt, prev)
		if err != nil {
			return ImportResult{}, err
		}
		remoteHead, err := g.RemoteBranchHead(repo.RemoteURL, credJSON, branch)
		if err != nil {
			return ImportResult{}, importGitError("re-check remote head", err)
		}
		if remoteHead == headSHA {
			seq, err := deps.Store.SnapshotHead(ctx, repo.ID)
			if err != nil {
				return ImportResult{}, err
			}
			return ImportResult{Snapshots: int(seq - startHead), Files: files, HeadSHA: headSHA}, nil
		}
		if attempt >= importMaxAttempts {
			return ImportResult{}, errImportHeadMoved
		}
		log.Printf("[pubobs] import %s: remote %s moved during import (%s -> %s), re-importing", repo.ID, branch, headSHA, remoteHead)
		prev = headSHA
	}
}

// newImportClone makes a fresh temp dir for a clone; the caller removes the
// returned tmp.
func newImportClone() (tmp, dir string, err error) {
	base := importTempBase
	if base == "" {
		base = os.TempDir()
	}
	tmp, err = os.MkdirTemp(base, "pubobs-import-")
	if err != nil {
		return "", "", fmt.Errorf("create temp dir: %w", err)
	}
	return tmp, filepath.Join(tmp, "repo"), nil
}

// importHeadAttempt clones the remote into a fresh temp dir (removed before
// returning), commits every tracked file at its head as one snapshot (paths
// no longer at the head are deleted), and verifies the native head against
// git's blob SHAs.
func importHeadAttempt(ctx context.Context, g *gitcache.GitRunner, cs *contentstore.Store, repo *model.Repo, credJSON, author, authorName, message string, attempt int) (headSHA, branch string, files int, err error) {
	tmp, dir, err := newImportClone()
	if err != nil {
		return "", "", 0, err
	}
	defer os.RemoveAll(tmp)

	if err := g.Clone(dir, repo.RemoteURL, credJSON, repo.DefaultBranch); err != nil {
		return "", "", 0, importGitError("clone", err)
	}
	if headSHA, err = g.RevParseHEAD(dir); err != nil {
		return "", "", 0, fmt.Errorf("%w: the remote has no commits to import", errImportUnsupported)
	}
	if branch, err = g.CurrentBranch(dir); err != nil {
		return "", "", 0, importGitError("read cloned branch", err)
	}
	if branch != repo.DefaultBranch {
		log.Printf("[pubobs] import %s: cloned branch %q, not the configured default branch %q (Clone fell back to the remote's default)", repo.ID, branch, repo.DefaultBranch)
	}
	entries, err := g.LsTree(dir, headSHA)
	if err != nil {
		return "", "", 0, importGitError("list files", err)
	}
	if err := checkImportEntries(entries); err != nil {
		return "", "", 0, err
	}
	shas := make([]string, 0, len(entries))
	seenSHA := map[string]bool{}
	for _, e := range entries {
		if !seenSHA[e.SHA] {
			seenSHA[e.SHA] = true
			shas = append(shas, e.SHA)
		}
	}
	blobs, err := g.ReadBlobs(dir, shas)
	if err != nil {
		return "", "", 0, importGitError("read files", err)
	}

	head, err := cs.Head(ctx, repo.ID)
	if err != nil {
		return "", "", 0, fmt.Errorf("read native head: %w", err)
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
		return "", "", 0, fmt.Errorf("commit imported files: %w", err)
	}
	if importAfterCommitHook != nil {
		importAfterCommitHook(attempt)
	}
	if err := verifyImportedHead(ctx, cs, repo.ID, entries); err != nil {
		return "", "", 0, err
	}
	return headSHA, branch, len(entries), nil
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
			log.Printf("[pubobs] imported repo %s into native storage: %d file(s), %d snapshot(s), git head %s", id, res.Files, res.Snapshots, res.HeadSHA)
			writeJSON(w, http.StatusOK, map[string]int{"snapshots": res.Snapshots, "files": res.Files})
			return
		}
		log.Printf("[pubobs] imported repo %s into native storage with history: %d commit(s) replayed, %d snapshot(s), %d file(s), %d historical entr(ies) skipped, git head %s",
			id, res.HistoryCommits, res.Snapshots, res.Files, res.SkippedHistoryTotal, res.HeadSHA)
		examples := res.SkippedHistoryEntries
		if examples == nil {
			examples = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"snapshots":       res.Snapshots,
			"files":           res.Files,
			"history_commits": res.HistoryCommits,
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
