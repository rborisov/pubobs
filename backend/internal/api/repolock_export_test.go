package api

import (
	"context"
	"time"
)

// MigratingRepos exposes the package's migration write-lock to api_test.
var MigratingRepos = &migratingRepos

// CommentStripe exposes the comment lock striping to api_test.
func CommentStripe(repoID, path string) any { return commentStripe(repoID, path) }

// ImportToNative exposes importToNative to api_test.
func ImportToNative(ctx context.Context, deps *Deps, repoID string, opts ImportOpts) (ImportResult, error) {
	return importToNative(ctx, deps, repoID, opts)
}

// SetImportAfterCommitHook installs f as the hook run after each import
// attempt's commit and before its verification; the returned func restores
// the previous hook.
func SetImportAfterCommitHook(f func(attempt int)) (restore func()) {
	old := importAfterCommitHook
	importAfterCommitHook = f
	return func() { importAfterCommitHook = old }
}

// SetImportTempBase makes import clones live under dir.
func SetImportTempBase(dir string) (restore func()) {
	old := importTempBase
	importTempBase = dir
	return func() { importTempBase = old }
}

// SetImportLockWait bounds how long an import waits for in-flight syncs.
func SetImportLockWait(d time.Duration) (restore func()) {
	old := importLockWait
	importLockWait = d
	return func() { importLockWait = old }
}

// SetAfterRepoWriteBeginHook installs f as the hook run after a repo write's
// Begin and before its repo re-read.
func SetAfterRepoWriteBeginHook(f func(repoID string)) (restore func()) {
	old := afterRepoWriteBegin
	afterRepoWriteBegin = f
	return func() { afterRepoWriteBegin = old }
}

// SetImportBlobBatchHook installs f, run before each history-import blob
// batch read with the commit and the blob shas it reads.
func SetImportBlobBatchHook(f func(commit string, shas []string)) (restore func()) {
	old := importBlobBatchHook
	importBlobBatchHook = f
	return func() { importBlobBatchHook = old }
}

// ResetMigrateJobs empties the bulk-migration job registry (waiting for no
// job); the returned func empties it again, for t.Cleanup.
func ResetMigrateJobs() (cleanup func()) {
	migrateJobs.reset()
	return migrateJobs.reset
}

// SetImportNormalizeHook installs f, run with "before-commit" and
// "after-commit" around the comment normalization snapshot.
func SetImportNormalizeHook(f func(stage string)) (restore func()) {
	old := importNormalizeHook
	importNormalizeHook = f
	return func() { importNormalizeHook = old }
}

// SetAssignStorageLockWait bounds how long a storage assignment waits for
// in-flight writes to drain.
func SetAssignStorageLockWait(d time.Duration) (restore func()) {
	old := assignStorageLockWait
	assignStorageLockWait = d
	return func() { assignStorageLockWait = old }
}
