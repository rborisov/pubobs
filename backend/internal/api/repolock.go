package api

import "sync"

// repoLockSet is a set of per-repo try-locks. Unlike a mutex, Lock never
// blocks: it reports whether the caller now holds the repo.
type repoLockSet struct {
	mu     sync.Mutex
	locked map[string]bool
}

// Lock takes repoID's lock if it is free and reports whether it did.
func (ls *repoLockSet) Lock(repoID string) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.locked[repoID] {
		return false
	}
	if ls.locked == nil {
		ls.locked = map[string]bool{}
	}
	ls.locked[repoID] = true
	return true
}

// Unlock releases repoID's lock; releasing a free lock is a no-op.
func (ls *repoLockSet) Unlock(repoID string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	delete(ls.locked, repoID)
}

// IsLocked reports whether repoID's lock is held.
func (ls *repoLockSet) IsLocked(repoID string) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.locked[repoID]
}

// migratingRepos holds the repos being imported from git into the native
// store (spec §5.4). Syncs to a held repo are refused with 503 so the import
// cannot miss a write that lands after its clone.
var migratingRepos repoLockSet
