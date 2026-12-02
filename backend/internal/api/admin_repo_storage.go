// backend/internal/api/admin_repo_storage.go
package api

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/jobs"
)

// assignStorageLockWait bounds how long a storage assignment waits for the
// repo's in-flight writes (syncs, comments) to drain.
var assignStorageLockWait = 30 * time.Second

type assignStorageBody struct {
	StorageDestinationID *string `json:"storage_destination_id"` // null = local
}

// sameDestination reports whether two storage-destination pointers refer to the
// same destination by VALUE: equal when both are nil (local) or both non-nil
// with equal ids.
func sameDestination(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func handleAdminAssignRepoStorage(deps *Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims := auth.ClaimsFromContext(r.Context())
		if !requireAdmin(claims, w) {
			return
		}
		repoID := chi.URLParam(r, "id")
		// Reassigns the destination imports and native commits write to, so
		// it takes the repo's EXCLUSIVE lock (a shared Begin would not
		// exclude a first native commit still uploading its blobs to the old
		// destination: it would land there after the head check below and
		// be stranded). Acquire refuses new writes and drains in-flight
		// ones, so any first commit has either landed (head > 0 → 409) or
		// starts after the row update and resolves the new destination.
		// A repo held by an import is refused at once.
		if migratingRepos.IsLocked(repoID) {
			writeError(w, http.StatusServiceUnavailable, "repo is migrating")
			return
		}
		if !migratingRepos.Acquire(repoID, assignStorageLockWait) {
			writeError(w, http.StatusServiceUnavailable, "repo is migrating or busy with a sync; try again")
			return
		}
		// Released when the handler returns: the render/asset migration
		// goroutine below does not need it.
		defer migratingRepos.Release(repoID)
		repo, err := deps.Store.GetRepo(r.Context(), repoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "repo lookup failed")
			return
		}
		if repo == nil {
			writeError(w, http.StatusNotFound, "repo not found")
			return
		}
		// Snapshot content (native history, including a git repo's leftover
		// native history) is not migrated, so the destination may change
		// only while the repo has no stored versions, whatever its backend.
		// Read under the lock, like the row.
		head, err := deps.Store.SnapshotHead(r.Context(), repoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "read snapshot head failed")
			return
		}
		if head > 0 {
			writeError(w, http.StatusConflict, "this repository already has stored versions; its storage destination can no longer be changed")
			return
		}
		if repo.MigrationStatus == "running" {
			writeError(w, http.StatusConflict, "a migration is already running for this repo")
			return
		}
		var b assignStorageBody
		if err := readJSON(r, &b); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		// Validate the target destination exists (nil = local is always valid).
		if b.StorageDestinationID != nil {
			if _, err := deps.Store.GetStorageDestination(r.Context(), *b.StorageDestinationID); err != nil {
				writeError(w, http.StatusBadRequest, "unknown destination")
				return
			}
		}

		oldDest := repo.StorageDestinationID
		newDest := b.StorageDestinationID

		// No-op reassignment: the requested destination equals the current one.
		// Source and destination stores would alias the SAME objects, so a
		// migration would copy each key onto itself and then DELETE it — wiping
		// the repo's renders/assets. Short-circuit before touching anything.
		if sameDestination(oldDest, newDest) {
			writeJSON(w, http.StatusOK, map[string]string{"status": "unchanged"})
			return
		}

		// Resolve source (old) and dest (new) store pairs BEFORE reassigning,
		// so the source still points at where the data currently lives.
		srcRender, srcAssetPlain, ok1 := deps.Resolver.StoresForDestination(oldDest)
		dstRender, dstAssetPlain, ok2 := deps.Resolver.StoresForDestination(newDest)
		if !ok1 || !ok2 {
			writeError(w, http.StatusInternalServerError, "resolve storage failed")
			return
		}

		// Persist the new assignment immediately (reads/writes go to the new
		// destination from now on; migration moves the existing data over).
		if err := deps.Store.SetRepoStorageDestination(r.Context(), repoID, newDest); err != nil {
			writeError(w, http.StatusInternalServerError, "assign destination failed")
			return
		}
		if err := deps.Store.SetRepoMigrationStatus(r.Context(), repoID, "running", 0, 0); err != nil {
			writeError(w, http.StatusInternalServerError, "set migration status failed")
			return
		}

		go func() {
			ctx := context.Background()
			migrated, failed, merr := jobs.RunRepoMigration(ctx, repoID, srcRender, dstRender, srcAssetPlain, dstAssetPlain)
			status := "done"
			if merr != nil || failed > 0 {
				status = "failed"
			}
			if err := deps.Store.SetRepoMigrationStatus(ctx, repoID, status, migrated+failed, migrated); err != nil {
				log.Printf("repo-migration: final status write for %s failed: %v", repoID, err)
			}
		}()

		writeJSON(w, http.StatusAccepted, map[string]string{"status": "running"})
	}
}
