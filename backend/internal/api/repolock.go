package api

import (
	"net/http"
	"sync"
	"time"

	"github.com/pubobs/backend/internal/model"
)

// repoLockSet is the per-repo migration lock (spec §5.4). Syncs register as
// in-flight with Begin; a migration marks the repo with Acquire, which makes
// every later Begin fail and then waits for the syncs already in flight to
// end, so the import never misses a write that was mid-way when it started.
type repoLockSet struct {
	mu        sync.Mutex
	migrating map[string]bool
	inflight  map[string]int
	// drained[repoID] is closed when the repo's in-flight count drops to
	// zero while a migration is waiting on it.
	drained map[string]chan struct{}
}

// Begin registers an in-flight sync for repoID. ok is false when the repo is
// held for migration; otherwise end must be called when the sync is done
// (calling it more than once is harmless).
func (ls *repoLockSet) Begin(repoID string) (end func(), ok bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.migrating[repoID] {
		return nil, false
	}
	if ls.inflight == nil {
		ls.inflight = map[string]int{}
	}
	ls.inflight[repoID]++
	var once sync.Once
	return func() { once.Do(func() { ls.end(repoID) }) }, true
}

func (ls *repoLockSet) end(repoID string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.inflight[repoID]--
	if ls.inflight[repoID] > 0 {
		return
	}
	delete(ls.inflight, repoID)
	if ch, ok := ls.drained[repoID]; ok {
		close(ch)
		delete(ls.drained, repoID)
	}
}

// Acquire marks repoID as migrating (new Begins now fail) and waits up to
// wait for its in-flight syncs to end. It returns false, leaving the repo
// unlocked, if the repo is already held or the syncs do not drain in time.
func (ls *repoLockSet) Acquire(repoID string, wait time.Duration) bool {
	ls.mu.Lock()
	if ls.migrating[repoID] {
		ls.mu.Unlock()
		return false
	}
	if ls.migrating == nil {
		ls.migrating = map[string]bool{}
	}
	ls.migrating[repoID] = true
	if ls.inflight[repoID] == 0 {
		ls.mu.Unlock()
		return true
	}
	if ls.drained == nil {
		ls.drained = map[string]chan struct{}{}
	}
	// Only the single holder of the migrating mark ever waits, so one
	// channel per repo is enough.
	ch := make(chan struct{})
	ls.drained[repoID] = ch
	ls.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.inflight[repoID] == 0 {
		return true // drained just as the timer fired
	}
	delete(ls.drained, repoID)
	delete(ls.migrating, repoID)
	return false
}

// Release clears repoID's migration mark; releasing a free repo is a no-op.
func (ls *repoLockSet) Release(repoID string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	delete(ls.migrating, repoID)
}

// IsLocked reports whether repoID is held for migration.
func (ls *repoLockSet) IsLocked(repoID string) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.migrating[repoID]
}

// migratingRepos holds the repos being imported from git into the native
// store (spec §5.4). Syncs to a held repo are refused with 503 so the import
// cannot miss a write that lands after its clone.
var migratingRepos repoLockSet

// afterRepoWriteBegin, if set (tests only), runs right after a repo write
// registers in flight and before it re-reads the repo row.
var afterRepoWriteBegin func(repoID string)

// beginRepoWrite registers a repo write (sync, comment, admin repo change) as in flight for the
// rest of the handler and returns the repo row re-read after registering, so
// the caller routes by the backend the repo has now: a row loaded earlier may
// predate an import's flip to native, and a write routed by it would go to
// git and be lost. While the repo is migrating it answers 503 and ok is false;
// otherwise the caller must defer end().
func beginRepoWrite(w http.ResponseWriter, r *http.Request, deps *Deps, repoID string) (repo *model.Repo, end func(), ok bool) {
	end, ok = migratingRepos.Begin(repoID)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "repo is migrating")
		return nil, nil, false
	}
	if afterRepoWriteBegin != nil {
		afterRepoWriteBegin(repoID)
	}
	repo, err := deps.Store.GetRepo(r.Context(), repoID)
	if err != nil {
		end()
		writeError(w, http.StatusInternalServerError, "repo lookup failed")
		return nil, nil, false
	}
	if repo == nil {
		end()
		writeError(w, http.StatusNotFound, "repo not found")
		return nil, nil, false
	}
	return repo, end, true
}

// beginGitRepoWrite is beginRepoWrite for handlers that write git-only state
// (credentials, strict mode, the legacy git import): it also refuses a repo
// that is native by the re-read row (400), so a request that waited out a
// migration cannot write git state onto the now-native repo.
func beginGitRepoWrite(w http.ResponseWriter, r *http.Request, deps *Deps, repoID string) (repo *model.Repo, end func(), ok bool) {
	repo, end, ok = beginRepoWrite(w, r, deps, repoID)
	if !ok {
		return nil, nil, false
	}
	if repo.ContentBackend == contentBackendNative {
		end()
		writeError(w, http.StatusBadRequest, "git credentials do not apply to native repos")
		return nil, nil, false
	}
	return repo, end, true
}
