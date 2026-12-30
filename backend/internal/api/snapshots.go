package api

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/model"
)

const (
	contentBackendNative = "native"
	contentBackendGit    = "git"
)

const (
	defaultSnapshotLimit = 50
	maxSnapshotLimit     = 200
)

// nativeRepo resolves the {id} repo for a native-storage endpoint: it checks
// the repo exists, the caller holds at least minRole (instance admins pass),
// the repo uses native storage, and returns its content store. On failure it
// has already written the response.
func nativeRepo(deps *Deps, w http.ResponseWriter, r *http.Request, minRole string) (repoID string, cs *contentstore.Store, ok bool) {
	claims := auth.ClaimsFromContext(r.Context())
	repoID = chi.URLParam(r, "id")
	repo, err := deps.Store.GetRepo(r.Context(), repoID)
	if err != nil || repo == nil {
		writeError(w, http.StatusNotFound, "repo not found")
		return "", nil, false
	}
	role, _ := deps.Store.GetUserRole(r.Context(), claims.UserID, repoID)
	if !claims.IsAdmin && !model.RoleAtLeast(role, minRole) {
		writeError(w, http.StatusForbidden, minRole+" role required")
		return "", nil, false
	}
	if repo.ContentBackend != contentBackendNative {
		writeError(w, http.StatusBadRequest, "repo does not use native storage")
		return "", nil, false
	}
	cs, ok = contentFor(deps, w, r, repoID)
	return repoID, cs, ok
}

func contentFor(deps *Deps, w http.ResponseWriter, r *http.Request, repoID string) (*contentstore.Store, bool) {
	if deps.Content == nil {
		writeError(w, http.StatusInternalServerError, "content store unavailable")
		return nil, false
	}
	cs, err := deps.Content(r.Context(), repoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "content store unavailable")
		return nil, false
	}
	return cs, true
}

const historyBehindMessage = `server history is behind its storage; ask an editor to run "Rebuild history" in the web UI`

// writeContentError maps contentstore errors to HTTP statuses.
func writeContentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, contentstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, contentstore.ErrInvalidPath):
		writeError(w, http.StatusBadRequest, "invalid path")
	case errors.Is(err, contentstore.ErrHistoryBehind):
		writeError(w, http.StatusConflict, historyBehindMessage)
	case errors.Is(err, contentstore.ErrContention):
		writeError(w, http.StatusServiceUnavailable, "too much contention, retry")
	default:
		writeError(w, http.StatusInternalServerError, "content store error")
	}
}

type snapshotJSON struct {
	Seq       int64     `json:"seq"`
	Parent    int64     `json:"parent"`
	Author    string    `json:"author"`
	Message   string    `json:"message"`
	FileCount int       `json:"file_count"`
	CreatedAt time.Time `json:"created_at"`
}

// handleListSnapshots lists a native repo's history, newest first. Query:
// limit (default 50, max 200), before (return seq < before).
func handleListSnapshots(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoID, _, ok := nativeRepo(deps, w, r, "reader")
		if !ok {
			return
		}
		limit := defaultSnapshotLimit
		if v := r.URL.Query().Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, "invalid limit")
				return
			}
			limit = min(n, maxSnapshotLimit)
		}
		var before int64
		if v := r.URL.Query().Get("before"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "invalid before")
				return
			}
			before = n
		}
		rows, err := deps.Store.ListSnapshots(r.Context(), repoID, limit, before)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list snapshots failed")
			return
		}
		out := make([]snapshotJSON, 0, len(rows))
		for _, row := range rows {
			out = append(out, snapshotJSON{row.Seq, row.ParentSeq, row.AuthorUserID, row.Message, row.FileCount, row.CreatedAt})
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleReadSnapshotFile serves one file of snapshot {seq} verbatim.
func handleReadSnapshotFile(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoID, cs, ok := nativeRepo(deps, w, r, "reader")
		if !ok {
			return
		}
		seq, err := strconv.ParseInt(chi.URLParam(r, "seq"), 10, 64)
		if err != nil || seq < 1 {
			writeError(w, http.StatusBadRequest, "invalid seq")
			return
		}
		data, ref, err := cs.ReadFile(r.Context(), repoID, seq, wildcardPath(r))
		if err != nil {
			writeContentError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("ETag", `"`+ref.Ver+`"`)
		w.WriteHeader(http.StatusOK)
		w.Write(data)
	}
}

// handleRestore writes a new snapshot from an old one (whole repo, or just
// body.path). Editor role.
//
// Restore only writes content: it does not prune note rows or render blobs
// of notes absent from the restored manifest, so after a whole-repo restore
// such notes can stay listed with their last render. Restore is API-only in
// v1.
func handleRestore(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoID, cs, ok := nativeRepo(deps, w, r, "editor")
		if !ok {
			return
		}
		var body struct {
			Seq  int64  `json:"seq"`
			Path string `json:"path"`
		}
		if err := readJSON(r, &body); err != nil || body.Seq < 1 {
			writeError(w, http.StatusBadRequest, "body must be {\"seq\":N,\"path\":\"optional\"}")
			return
		}
		claims := auth.ClaimsFromContext(r.Context())
		seq, err := cs.Restore(r.Context(), repoID, body.Seq, body.Path, claims.UserID)
		if err != nil {
			writeContentError(w, err)
			return
		}
		deps.Store.TouchLastUsedAt(r.Context(), repoID)
		writeJSON(w, http.StatusOK, map[string]int64{"seq": seq})
	}
}

// wildcardPath is the route's "*" part, decoded. chi routes on RawPath when a
// URL has one, and then leaves the parameter percent-encoded.
func wildcardPath(r *http.Request) string {
	p := chi.URLParam(r, "*")
	if r.URL.RawPath == "" {
		return p
	}
	if decoded, err := url.PathUnescape(p); err == nil {
		return decoded
	}
	return p
}

// notePathParam is wildcardPath for the note, render and asset routes, whose
// paths reach the stores: a decoded path that leaves the repo is answered 404.
func notePathParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := wildcardPath(r)
	if !validRepoPath(p) {
		writeError(w, http.StatusNotFound, "not found")
		return "", false
	}
	return p, true
}
