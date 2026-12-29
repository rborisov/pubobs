package api

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"time"
)

type fileVersionJSON struct {
	Seq        int64     `json:"seq"`
	Kind       string    `json:"kind"`
	AuthorName string    `json:"author_name"`
	Message    string    `json:"message"`
	CreatedAt  time.Time `json:"created_at"`
}

// authorName is the user's name, else email, else the stored author string
// (a guest commenter, or the display name of a rebuilt row).
func authorName(ctx context.Context, deps *Deps, author string) string {
	u, err := deps.Store.GetUserByID(ctx, author)
	if err != nil || u == nil {
		return author
	}
	if u.Name != "" {
		return u.Name
	}
	return u.Email
}

// handleFileHistory lists the versions in which one file changed, newest
// first. Query: path (required), limit (default 50, max 200), before.
func handleFileHistory(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoID, cs, ok := nativeRepo(deps, w, r, "reader")
		if !ok {
			return
		}
		q := r.URL.Query()
		path := q.Get("path")
		if path == "" {
			writeError(w, http.StatusBadRequest, "path is required")
			return
		}
		limit := defaultSnapshotLimit
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, "invalid limit")
				return
			}
			limit = min(n, maxSnapshotLimit)
		}
		var before int64
		if v := q.Get("before"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "invalid before")
				return
			}
			before = n
		}
		if err := cs.IndexPending(r.Context(), repoID); err != nil {
			log.Printf("[pubobs] index history of %s: %v", repoID, err)
			writeContentError(w, err)
			return
		}
		rows, err := deps.Store.FileVersions(r.Context(), repoID, path, limit, before)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "list history failed")
			return
		}
		names := map[string]string{}
		out := make([]fileVersionJSON, 0, len(rows))
		for _, row := range rows {
			name, seen := names[row.AuthorUserID]
			if !seen {
				name = authorName(r.Context(), deps, row.AuthorUserID)
				names[row.AuthorUserID] = name
			}
			out = append(out, fileVersionJSON{row.Seq, row.Kind, name, row.Message, row.CreatedAt})
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleRebuildHistory recreates a repo's history index from its storage.
// Editor role.
func handleRebuildHistory(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoID, cs, ok := nativeRepo(deps, w, r, "editor")
		if !ok {
			return
		}
		res, err := cs.Rebuild(r.Context(), repoID)
		if err != nil {
			log.Printf("[pubobs] rebuild history of %s: %v", repoID, err)
			writeError(w, http.StatusBadGateway, "rebuild failed: content store error")
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}
