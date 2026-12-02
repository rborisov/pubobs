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
	// History replays the default branch's first-parent commits (not
	// implemented yet: head-only import is the only mode).
	History bool
	// MaxCommits caps a history import.
	MaxCommits int
	// Actor is the user running the import; it authors the imported
	// snapshots when the repo has no owner.
	Actor string
}

// ImportResult describes a completed import.
type ImportResult struct {
	Snapshots int    // snapshots written
	Files     int    // files in the imported head
	HeadSHA   string // remote commit the native head was verified against
}

var (
	errImportHistory      = errors.New("history import not implemented yet")
	errImportRepoNotFound = errors.New("repo not found")
	errImportNotGit       = errors.New("repo already uses native storage")
	errImportHasSnapshots = errors.New("repo already has native snapshots that were not written by an import (was it rolled back to git?); remove them before importing again")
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

// importMessagePrefix starts the message of every snapshot an import writes;
// it identifies leftovers of a crashed import, which are safe to discard.
const importMessagePrefix = "Imported from "

var (
	// importLockWait bounds how long an import waits for in-flight syncs.
	importLockWait = 2 * time.Minute
	// importTempBase is the parent of the temporary clone ("" = os.TempDir()).
	// It is never the shared gitcache directory.
	importTempBase = ""
	// importAfterCommitHook, if set (tests only), runs after each attempt's
	// commit, while its clone still exists, and before any verification.
	importAfterCommitHook func(attempt int)
)

// importToNative imports git repo repoID into native storage and flips it to
// the native backend. On any failure the repo stays on git and the snapshots
// written by this import are removed, so a retry starts clean.
func importToNative(ctx context.Context, deps *Deps, repoID string, opts ImportOpts) (ImportResult, error) {
	if opts.History {
		return ImportResult{}, errImportHistory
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
	if err := discardImportSnapshots(ctx, deps, cs, repoID); err != nil {
		return ImportResult{}, err
	}
	credJSON, err := decryptCreds(deps, repo.EncryptedCreds)
	if err != nil {
		return ImportResult{}, fmt.Errorf("decrypt repo credentials: %w", err)
	}

	author := opts.Actor
	if repo.OwnerUserID != nil && *repo.OwnerUserID != "" {
		author = *repo.OwnerUserID
	}
	authorName := ""
	if u, err := deps.Store.GetUserByID(ctx, author); err == nil && u != nil {
		authorName = u.Name
		if authorName == "" {
			authorName = u.Email
		}
	}

	res, err := importHead(ctx, deps, cs, repo, credJSON, author, authorName)
	if err == nil {
		err = deps.Store.SetContentBackend(ctx, repoID, contentBackendNative)
	}
	if err != nil {
		// Cleanup must run even when the request context is gone.
		if cerr := discardImportSnapshots(context.WithoutCancel(ctx), deps, cs, repoID); cerr != nil {
			log.Printf("[pubobs] import %s: cleanup after failure: %v", repoID, cerr)
		}
		return ImportResult{}, err
	}
	return res, nil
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

// discardImportSnapshots deletes the native content and snapshot rows of a
// repo that is still on git, provided every snapshot was written by an
// import (a failed or crashed one). It never runs against a native repo, and
// refuses to delete snapshots of any other origin.
func discardImportSnapshots(ctx context.Context, deps *Deps, cs *contentstore.Store, repoID string) error {
	repo, err := deps.Store.GetRepo(ctx, repoID)
	if err != nil {
		return fmt.Errorf("repo lookup: %w", err)
	}
	if repo == nil || repo.ContentBackend != "git" {
		return fmt.Errorf("refusing to discard snapshots of repo %s: not on the git backend", repoID)
	}
	rows, err := deps.Store.ListSnapshots(ctx, repoID, importMaxAttempts+1, 0)
	if err != nil {
		return err
	}
	if len(rows) > importMaxAttempts {
		return errImportHasSnapshots
	}
	for _, r := range rows {
		if !strings.HasPrefix(r.Message, importMessagePrefix) {
			return errImportHasSnapshots
		}
	}
	// Always run: a crash mid-commit can leave a manifest with no row.
	if err := cs.DeleteRepo(ctx, repoID); err != nil {
		return fmt.Errorf("delete imported content: %w", err)
	}
	return deps.Store.DeleteRepoSnapshots(ctx, repoID)
}

// importHead imports the remote head, re-imports once if the remote moved
// while that ran, and returns once the native head matches the remote head.
func importHead(ctx context.Context, deps *Deps, cs *contentstore.Store, repo *model.Repo, credJSON, author, authorName string) (ImportResult, error) {
	g := gitcache.NewGitRunner()
	if deps.Cache != nil {
		g = deps.Cache.Runner()
	}
	message := importMessagePrefix + gitcache.Redact(repo.RemoteURL)
	for attempt := 1; ; attempt++ {
		headSHA, branch, files, err := importHeadAttempt(ctx, g, cs, repo, credJSON, author, authorName, message, attempt)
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
			return ImportResult{Snapshots: int(seq), Files: files, HeadSHA: headSHA}, nil
		}
		if attempt >= importMaxAttempts {
			return ImportResult{}, errImportHeadMoved
		}
		log.Printf("[pubobs] import %s: remote %s moved during import (%s -> %s), re-importing", repo.ID, branch, headSHA, remoteHead)
	}
}

// importHeadAttempt clones the remote into a fresh temp dir (removed before
// returning), commits every tracked file at its head as one snapshot (paths
// no longer at the head are deleted), and verifies the native head against
// git's blob SHAs.
func importHeadAttempt(ctx context.Context, g *gitcache.GitRunner, cs *contentstore.Store, repo *model.Repo, credJSON, author, authorName, message string, attempt int) (headSHA, branch string, files int, err error) {
	base := importTempBase
	if base == "" {
		base = os.TempDir()
	}
	tmp, err := os.MkdirTemp(base, "pubobs-import-")
	if err != nil {
		return "", "", 0, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "repo")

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
		switch {
		case e.Mode == "120000":
			bad = append(bad, fmt.Sprintf("%q (symlink)", e.Path))
		case e.Type == "commit":
			bad = append(bad, fmt.Sprintf("%q (submodule)", e.Path))
		case !e.IsRegularFile():
			bad = append(bad, fmt.Sprintf("%q (unsupported mode %s)", e.Path, e.Mode))
		case !utf8.ValidString(e.Path) || !validRepoPath(e.Path) || !contentstore.ValidPath(e.Path):
			bad = append(bad, fmt.Sprintf("%q (invalid path)", e.Path))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: unsupported entries: %s", errImportUnsupported, strings.Join(bad, ", "))
	}
	return nil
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
// disconnects does not abort it. Executable files (mode 100755) are imported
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
		if body.History {
			writeError(w, http.StatusBadRequest, "history import not available yet")
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), importTimeout)
		defer cancel()
		res, err := importToNative(ctx, deps, id, ImportOpts{MaxCommits: body.MaxCommits, Actor: claims.UserID})
		if err != nil {
			writeImportError(w, id, err)
			return
		}
		log.Printf("[pubobs] imported repo %s into native storage: %d file(s), %d snapshot(s), git head %s", id, res.Files, res.Snapshots, res.HeadSHA)
		writeJSON(w, http.StatusOK, map[string]int{"snapshots": res.Snapshots, "files": res.Files})
	}
}

func writeImportError(w http.ResponseWriter, repoID string, err error) {
	msg := gitcache.Redact(err.Error())
	switch {
	case errors.Is(err, errImportRepoNotFound):
		writeError(w, http.StatusNotFound, "repo not found")
	case errors.Is(err, errImportNotGit), errors.Is(err, errImportHasSnapshots), errors.Is(err, errImportHeadMoved):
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
