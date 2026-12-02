package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/model"
)

// BaseVer on every item is the ver the client last pulled or pushed for that
// path ("" = new). It is only checked for native repos, and only when the
// request says "versioned": true (see handleSync); git repos ignore it.
// Assets accept a base_ver but it is never checked (last writer wins).

type syncAssetPayload struct {
	Path    string `json:"path"`
	Content string `json:"content"` // base64-encoded binary
	BaseVer string `json:"base_ver"`
}

type syncFilePayload struct {
	Path          string         `json:"path"`
	MDContent     string         `json:"md_content"`
	EncryptedHTML string         `json:"encrypted_html"`
	Frontmatter   map[string]any `json:"frontmatter"`
	BaseVer       string         `json:"base_ver"`
}

// syncDataFilePayload is a non-note text file (CSV/JSON/YAML/base) synced
// verbatim. Unlike syncFilePayload it carries no rendered HTML and no
// frontmatter: it is never rendered, never encrypted, and never becomes a note.
type syncDataFilePayload struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	BaseVer string `json:"base_ver"`
}

// syncDeletedPath is one deleted_paths entry. It accepts both the legacy
// bare-string form ("a.md", no base_ver) and the object form
// {"path":"a.md","base_ver":"..."}; the two may be mixed in one list.
type syncDeletedPath struct {
	Path    string
	BaseVer string
}

func (d *syncDeletedPath) UnmarshalJSON(b []byte) error {
	var p string
	if err := json.Unmarshal(b, &p); err == nil {
		*d = syncDeletedPath{Path: p}
		return nil
	}
	var obj struct {
		Path    string `json:"path"`
		BaseVer string `json:"base_ver"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return fmt.Errorf("deleted_paths entry must be a string or {path, base_ver}: %w", err)
	}
	*d = syncDeletedPath{Path: obj.Path, BaseVer: obj.BaseVer}
	return nil
}

func handleSync(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		repoID := chi.URLParam(r, "id")

		repo, err := deps.Store.GetRepo(r.Context(), repoID)
		if err != nil || repo == nil {
			writeError(w, http.StatusNotFound, "repo not found")
			return
		}
		role, err := deps.Store.GetUserRole(r.Context(), claims.UserID, repoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "role check failed")
			return
		}
		if !claims.IsAdmin && !model.RoleAtLeast(role, "editor") {
			writeError(w, http.StatusForbidden, "editor role required")
			return
		}

		// An import from git into the native store is running for this repo
		// (spec §5.4): refuse writes in both modes until it finishes. A sync
		// that gets past Begin is in flight for the rest of the handler, and
		// an import waits for it to end before cloning.
		endSync, ok := migratingRepos.Begin(repoID)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "repo is migrating")
			return
		}
		defer endSync()
		// Re-read the repo now that it cannot change backend under us: an
		// import may have flipped it to native after the lookup above, and
		// a sync routed by that stale row would write to git and be lost.
		repo, err = deps.Store.GetRepo(r.Context(), repoID)
		if err != nil || repo == nil {
			writeError(w, http.StatusNotFound, "repo not found")
			return
		}

		native := repo.ContentBackend == contentBackendNative

		// Check disk space live rather than trusting the periodically-cached
		// health row (refreshed at most once per PUBOBS_CACHE_CHECK_INTERVAL,
		// default 1h): a stale "crit" reading would otherwise keep rejecting
		// syncs for up to an hour after an operator has already freed up
		// space. A single statfs call is cheap enough to do on every sync, so
		// there's no need to trade correctness for cost here. The cached
		// value is still fine for the admin dashboard's informational health
		// display, which isn't gating any action. Native repos never touch
		// the git cache's disk, so the gate does not apply to them.
		if !native && deps.Cache != nil {
			if status, _, _, err := deps.Cache.DiskStatus(deps.Config.DiskWarnPct, deps.Config.DiskCritPct); err == nil && status == "crit" {
				writeError(w, http.StatusInsufficientStorage, "disk critically low — sync rejected")
				return
			}
		}

		var payload struct {
			Files        []syncFilePayload     `json:"files"`
			Assets       []syncAssetPayload    `json:"assets"`
			DataFiles    []syncDataFilePayload `json:"data_files"`
			DeletedPaths []syncDeletedPath     `json:"deleted_paths"`
			// Versioned is sent by plugins that track base_ver. It, and only
			// it, turns on the native per-file conflict check: an empty
			// base_ver is a legitimate "new file" in a versioned request, so
			// the presence of base_ver values cannot tell old clients from
			// new ones. Old plugins send neither and are accepted unchecked
			// for one release (spec §5.2).
			Versioned bool `json:"versioned"`
		}
		if err := readJSON(r, &payload); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		// Validate every client-supplied path before anything is written.
		// One rejection fails the whole request: a sync is a single commit,
		// and silently dropping one bad path would produce a commit the
		// client believes is complete but isn't.
		for _, f := range payload.Files {
			if !validRepoPath(f.Path) {
				writeError(w, http.StatusBadRequest, "invalid path: "+f.Path)
				return
			}
		}
		for _, a := range payload.Assets {
			if !validRepoPath(a.Path) {
				writeError(w, http.StatusBadRequest, "invalid path: "+a.Path)
				return
			}
		}
		deletedPaths := make([]string, 0, len(payload.DeletedPaths))
		for _, d := range payload.DeletedPaths {
			if !validRepoPath(d.Path) {
				writeError(w, http.StatusBadRequest, "invalid path: "+d.Path)
				return
			}
			deletedPaths = append(deletedPaths, d.Path)
		}
		for _, d := range payload.DataFiles {
			if !validRepoPath(d.Path) {
				writeError(w, http.StatusBadRequest, "invalid path: "+d.Path)
				return
			}
			// A .md path must never arrive as a data file. The data-file write
			// bypasses the note pipeline entirely, so it would put new content
			// in git while the note row, snapshot and render blob keep the old
			// one — a permanent disagreement between the reader and the repo.
			// (And when the same path appears in both lists, the data-file
			// write is appended to cacheFiles last and silently wins.) The list
			// endpoint already refuses "md" as an extension; this is the same
			// rule on the write path, which only the plugin enforced so far.
			if strings.HasSuffix(strings.ToLower(d.Path), ".md") {
				writeError(w, http.StatusBadRequest, "md files sync as notes, not data files: "+d.Path)
				return
			}
		}

		// Data files join the same commit as the notes. At the storage layer
		// the two are the same operation (write text to a path), so they
		// share cacheFiles; the distinction lives in the note-pipeline loop
		// below, which iterates payload.Files only — that is what keeps a
		// .csv from becoming a note.
		cacheFiles := make([]gitcache.SyncFile, 0, len(payload.Files)+len(payload.DataFiles))
		for _, f := range payload.Files {
			cacheFiles = append(cacheFiles, gitcache.SyncFile{
				Path:      f.Path,
				MDContent: f.MDContent,
			})
		}
		// skippedPaths is reported back to the client so a data file that
		// silently vanished from the commit isn't mistaken for one that
		// synced. Initialized non-nil so it serializes as [] rather than
		// null when nothing is skipped.
		skippedPaths := []gitcache.SkippedDataFile{}
		keptDataFiles := make([]syncDataFilePayload, 0, len(payload.DataFiles))
		for _, d := range payload.DataFiles {
			// Re-enforced server-side: the client's own cap is a setting, not
			// a guarantee.
			if len(d.Content) > gitcache.MaxDataFileBytes {
				fmt.Printf("sync %s: skipping oversized data file %s (%d bytes)\n", repoID, d.Path, len(d.Content))
				skippedPaths = append(skippedPaths, gitcache.SkippedDataFile{
					Path:   d.Path,
					Size:   int64(len(d.Content)),
					Reason: "too_large",
				})
				continue
			}
			keptDataFiles = append(keptDataFiles, d)
			cacheFiles = append(cacheFiles, gitcache.SyncFile{
				Path:      d.Path,
				MDContent: d.Content,
			})
		}

		cacheAssets := make([]gitcache.SyncAsset, 0, len(payload.Assets))
		for _, a := range payload.Assets {
			data, err := base64.StdEncoding.DecodeString(a.Content)
			if err != nil {
				continue // skip malformed assets
			}
			cacheAssets = append(cacheAssets, gitcache.SyncAsset{Path: a.Path, Content: data})
		}

		user, err := deps.Store.GetUserByID(r.Context(), claims.UserID)
		if err != nil || user == nil {
			writeError(w, http.StatusInternalServerError, "user lookup failed")
			return
		}
		commitMsg := fmt.Sprintf("pubobs: sync %s by %s", time.Now().UTC().Format(time.RFC3339), user.Email)

		// sha identifies the write in the response: the git commit SHA, or
		// the native snapshot seq in string form.
		var sha string
		var seq int64
		if native {
			// The content-store commit runs before any note, render or asset
			// write, so a conflict (409) leaves no side effects behind.
			changes := make([]contentstore.Change, 0, len(payload.Files)+len(keptDataFiles)+len(cacheAssets)+len(payload.DeletedPaths))
			for _, f := range payload.Files {
				changes = append(changes, contentstore.Change{Path: f.Path, Content: []byte(f.MDContent), BaseVer: f.BaseVer})
			}
			for _, d := range keptDataFiles {
				changes = append(changes, contentstore.Change{Path: d.Path, Content: []byte(d.Content), BaseVer: d.BaseVer})
			}
			// Assets are last-writer-wins: they are never pulled, so the
			// plugin cannot know their ver, and an empty base_ver on a changed
			// asset (e.g. _pubobs/obsidian.css) would 409 forever. Any asset
			// base_ver is ignored. Notes, data files and deletions keep the
			// per-file check.
			for _, a := range cacheAssets {
				changes = append(changes, contentstore.Change{Path: a.Path, Content: a.Content, Force: true})
			}
			for _, d := range payload.DeletedPaths {
				changes = append(changes, contentstore.Change{Path: d.Path, BaseVer: d.BaseVer, Delete: true})
			}
			// One snapshot holds one entry per path, so a path named twice
			// (e.g. both written and deleted) has no single meaning. Git mode
			// let the last write win silently; here the request is refused.
			seen := make(map[string]bool, len(changes))
			for _, c := range changes {
				if seen[c.Path] {
					writeError(w, http.StatusBadRequest, "path appears more than once in sync: "+c.Path)
					return
				}
				seen[c.Path] = true
			}
			authorName := user.Name
			if authorName == "" {
				authorName = user.Email
			}
			cs, ok := contentFor(deps, w, r, repoID)
			if !ok {
				return
			}
			seq, err = cs.Commit(r.Context(), repoID, changes, claims.UserID, commitMsg, payload.Versioned, contentstore.WithAuthorName(authorName))
			if err != nil {
				writeNativeSyncError(w, repoID, err)
				return
			}
			sha = strconv.FormatInt(seq, 10)
		} else {
			credJSON, err := decryptCreds(deps, repo.EncryptedCreds)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "cred decrypt failed")
				return
			}

			// Owner service credential (clone/reads + fallback push).
			ownerCred := credJSON

			// Push credential = the syncing user's own (user, repo) credential.
			pushCred := ""
			encUserCred, ok, uerr := deps.Store.GetUserCredentialSecret(r.Context(), repoID, claims.UserID)
			if uerr != nil {
				writeError(w, http.StatusInternalServerError, "credential lookup failed")
				return
			}
			if ok {
				if pushCred, err = auth.DecryptCreds(deps.Config.SecretKey, encUserCred); err != nil {
					writeError(w, http.StatusInternalServerError, "credential decrypt failed")
					return
				}
			} else if repo.StrictCredentials {
				writeError(w, http.StatusForbidden, "configure your git credential for this repo before publishing")
				return
			}
			// Legacy mode (not strict) with no user cred: pushCred stays "" → Cache.Sync
			// falls back to the owner cred.

			authorName := user.Name
			authorEmail := user.Email
			// Prefer the syncing user's stored (repo, user) git credential identity
			// (git_name/git_email, set via PUT .../git-credential) over their plain
			// account name/email when present — lets a user commit under a distinct
			// git identity (e.g. matching their GitHub account) without changing
			// their pubobs account name/email. Falls back to the account identity
			// per-field: a credential with only one of git_name/git_email set keeps
			// the account value for the other.
			if gn, ge, ok, _ := deps.Store.GetUserCredentialGitIdentity(r.Context(), repoID, claims.UserID); ok {
				if gn != "" {
					authorName = gn
				}
				if ge != "" {
					authorEmail = ge
				}
			}

			sha, err = deps.Cache.Sync(r.Context(), repo, ownerCred, pushCred, cacheFiles, cacheAssets, deletedPaths, commitMsg, authorName, authorEmail)
			if err != nil {
				writeSyncError(w, repo.DefaultBranch, err)
				return
			}
		}

		// noteKeys carries each synced note's backend-authoritative encryption
		// key back to the plugin, keyed by the same vault-relative path the
		// plugin sent — so it always encrypts (and links to) notes using the
		// key the backend actually has on file, never one it invented
		// locally. GetOrCreateNoteKey is idempotent, so repeated syncs of the
		// same note always yield the same key here.
		noteKeys := make(map[string]string, len(payload.Files))
		for _, f := range payload.Files {
			// Comment files and _pubobs/ metadata are companion data, not
			// notes — never create note rows for them (they'd otherwise leak
			// into the notes list). Same rule as the import path.
			if isNonNotePath(f.Path) {
				continue
			}
			note, err := deps.Store.UpsertNote(r.Context(), repoID, f.Path)
			if err != nil {
				continue
			}
			if note == nil {
				continue
			}
			meta := extractMetadata(f.MDContent, f.Frontmatter)
			metaJSON, _ := json.Marshal(meta)
			if native {
				deps.Store.UpsertSnapshotSeq(r.Context(), note.ID, "", string(metaJSON), claims.UserID, seq)
			} else {
				deps.Store.UpsertSnapshot(r.Context(), note.ID, "", string(metaJSON), claims.UserID, sha)
			}
			deps.Store.UpsertNoteLinks(r.Context(), note.ID, meta.Links)
			if encBytes, err := base64.StdEncoding.DecodeString(f.EncryptedHTML); err == nil && len(encBytes) > 0 {
				if rstore, rerr := deps.Resolver.RenderStoreFor(r.Context(), repoID); rerr == nil {
					if werr := rstore.Write(repoID, f.Path, encBytes); werr != nil {
						fmt.Printf("renderstore write %s/%s: %v\n", repoID, f.Path, werr)
					}
				} else {
					fmt.Printf("resolve render store %s: %v\n", repoID, rerr)
				}
			}
			if key, kerr := deps.Store.GetOrCreateNoteKey(r.Context(), note.ID); kerr == nil {
				noteKeys[f.Path] = key
			} else {
				fmt.Printf("get-or-create note key %s/%s: %v\n", repoID, f.Path, kerr)
			}
		}

		for _, a := range cacheAssets {
			if astore, aerr := deps.Resolver.AssetStoreFor(r.Context(), repoID); aerr == nil {
				if werr := astore.Write(repoID, a.Path, a.Content); werr != nil {
					fmt.Printf("assetstore write %s/%s: %v\n", repoID, a.Path, werr)
				}
			} else {
				fmt.Printf("resolve asset store %s: %v\n", repoID, aerr)
			}
		}

		for _, p := range deletedPaths {
			deps.Store.DeleteNote(r.Context(), repoID, p)
			if rstore, rerr := deps.Resolver.RenderStoreFor(r.Context(), repoID); rerr == nil {
				if derr := rstore.Delete(repoID, p); derr != nil {
					fmt.Printf("renderstore delete %s/%s: %v\n", repoID, p, derr)
				}
			} else {
				fmt.Printf("resolve render store %s: %v\n", repoID, rerr)
			}
		}
		deps.Store.TouchLastUsedAt(r.Context(), repoID)

		resp := map[string]any{
			"commit_sha":    sha,
			"note_keys":     noteKeys,
			"skipped_paths": skippedPaths,
		}
		if native {
			resp["seq"] = seq
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// writeNativeSyncError maps a failed content-store commit. A conflict lists
// the paths whose base_ver no longer matches the head so the plugin can pull
// them; contention is transient. Anything else is a storage-backend failure,
// reported like a failed git push (502) without the raw error, which may
// name bucket or endpoint details.
func writeNativeSyncError(w http.ResponseWriter, repoID string, err error) {
	var conflict *contentstore.ConflictError
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "conflict", "paths": conflict.Paths})
	case errors.Is(err, contentstore.ErrInvalidPath):
		writeError(w, http.StatusBadRequest, "invalid path")
	case errors.Is(err, contentstore.ErrContention):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "too much contention, sync again")
	default:
		fmt.Printf("native sync %s: %v\n", repoID, err)
		writeError(w, http.StatusBadGateway, "sync failed: content store error")
	}
}

// writeSyncError maps a failed Cache.Sync onto a status and a message the
// person syncing can act on.
//
// The previous implementation matched the substring "rejected" anywhere in
// git's output and reported every hit as `push rejected: pull first, then
// sync`. That single line collapsed three unrelated failures — a token
// without write access, a protected/hook-guarded branch, and a genuine
// non-fast-forward — into the one diagnosis that is almost never the real
// cause here: Sync fetches and hard-resets to the remote tip immediately
// before it commits (getOrClone → FetchReset), so the local clone cannot be
// *persistently* behind the remote. It also advised a remedy that does not
// exist in this product — there is no user-facing "pull" of git history to
// perform — which is what made a brand-new repo whose credential simply
// could not write look like a merge conflict.
//
// Reasons are taken from gitcache.PushRejectionReason, which is scrubbed of
// the credentials embedded in the remote URL; raw err.Error() is never sent
// to the client for the same reason.
func writeSyncError(w http.ResponseWriter, branch string, err error) {
	if branch == "" {
		branch = "the default branch"
	}
	reason := gitcache.PushRejectionReason(err)

	switch {
	case errors.Is(err, gitcache.ErrGitNonFastForward):
		msg := fmt.Sprintf("the remote %s moved while this sync was in flight — sync again", branch)
		if reason != "" {
			msg += " (" + reason + ")"
		}
		writeError(w, http.StatusConflict, msg)

	case errors.Is(err, gitcache.ErrGitPushRejected):
		msg := fmt.Sprintf("the git remote refused the push to %s — check that the git credential used for this repo has write access to it", branch)
		if reason != "" {
			msg += ". Remote said: " + reason
		}
		writeError(w, http.StatusForbidden, msg)

	case errors.Is(err, gitcache.ErrGitAuthFailed):
		writeError(w, http.StatusForbidden, "the git remote rejected the credential for this repo — check the stored git credential")

	case errors.Is(err, gitcache.ErrGitOpTimedOut):
		writeError(w, http.StatusGatewayTimeout, "the git remote did not respond in time — try again")

	default:
		writeError(w, http.StatusBadGateway, "sync failed: "+gitcache.Redact(err.Error()))
	}
}

type noteMetadata struct {
	Headings    []string       `json:"headings"`
	Links       []string       `json:"links"`
	Tags        []string       `json:"tags"`
	Frontmatter map[string]any `json:"frontmatter"`
}

var (
	headingRE  = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)
	wikilinkRE = regexp.MustCompile(`\[\[([^\]|]+)`)
)

func extractMetadata(md string, frontmatter map[string]any) noteMetadata {
	var meta noteMetadata
	meta.Frontmatter = frontmatter
	for _, m := range headingRE.FindAllStringSubmatch(md, -1) {
		meta.Headings = append(meta.Headings, strings.TrimSpace(m[1]))
	}
	seen := map[string]bool{}
	for _, m := range wikilinkRE.FindAllStringSubmatch(md, -1) {
		link := strings.TrimSpace(m[1])
		if !seen[link] {
			meta.Links = append(meta.Links, link)
			seen[link] = true
		}
	}
	if tags, ok := frontmatter["tags"].([]any); ok {
		for _, t := range tags {
			if s, ok := t.(string); ok {
				meta.Tags = append(meta.Tags, s)
			}
		}
	}
	return meta
}

func decryptCreds(deps *Deps, encCreds string) (string, error) {
	if encCreds == "" {
		return "", nil
	}
	return auth.DecryptCreds(deps.Config.SecretKey, encCreds)
}
