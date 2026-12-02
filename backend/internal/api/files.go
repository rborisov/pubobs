package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/model"
)

func handleListFiles(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		repoID := chi.URLParam(r, "id")

		repo, err := deps.Store.GetRepo(r.Context(), repoID)
		if err != nil || repo == nil {
			writeError(w, http.StatusNotFound, "repo not found")
			return
		}
		role, _ := deps.Store.GetUserRole(r.Context(), claims.UserID, repoID)
		if !claims.IsAdmin && !model.RoleAtLeast(role, "reader") {
			writeError(w, http.StatusForbidden, "reader role required")
			return
		}

		if repo.ContentBackend == contentBackendNative {
			serveNativeFiles(deps, w, r, repoID)
			return
		}

		credJSON, err := decryptCreds(deps, repo.EncryptedCreds)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "cred decrypt failed")
			return
		}

		entries, err := deps.Cache.ListFiles(r.Context(), repo, credJSON)
		if err != nil {
			// Redacted for the same reason as handleListDataFiles: this error
			// carries git's raw stderr, which quotes the credentialed remote
			// URL on any clone/fetch failure, and reader role is all it takes
			// to reach this handler.
			writeError(w, http.StatusBadGateway, "list files failed: "+gitcache.Redact(err.Error()))
			return
		}
		if entries == nil {
			entries = []model.FileEntry{}
		}
		deps.Store.TouchLastUsedAt(r.Context(), repoID)
		writeJSON(w, http.StatusOK, entries)
	}
}

// serveNativeFiles answers GET /files for a native repo from the head
// manifest: the same note set git mode lists (every *.md), with the
// manifest ver as SHA. It never touches deps.Cache.
func serveNativeFiles(deps *Deps, w http.ResponseWriter, r *http.Request, repoID string) {
	cs, ok := contentFor(deps, w, r, repoID)
	if !ok {
		return
	}
	head, err := cs.Head(r.Context(), repoID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	entries := []model.FileEntry{}
	for _, f := range head.Files {
		if !strings.HasSuffix(f.Path, ".md") {
			continue
		}
		data, _, err := cs.ReadFile(r.Context(), repoID, head.Seq, f.Path)
		if err != nil {
			writeContentError(w, err)
			return
		}
		entries = append(entries, model.FileEntry{Path: f.Path, Content: string(data), SHA: f.Ver})
	}
	deps.Store.TouchLastUsedAt(r.Context(), repoID)
	writeJSON(w, http.StatusOK, entries)
}
