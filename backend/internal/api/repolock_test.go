package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/db"
	"github.com/pubobs/backend/internal/store"
	"github.com/stretchr/testify/require"
)

func TestRepoLockSet_acquireRelease(t *testing.T) {
	var ls repoLockSet
	require.False(t, ls.IsLocked("r1"))
	require.True(t, ls.Acquire("r1", 0))
	require.True(t, ls.IsLocked("r1"))
	require.False(t, ls.Acquire("r1", 0), "second Acquire on a held repo must fail")
	require.False(t, ls.IsLocked("r2"), "locks are per repo")
	require.True(t, ls.Acquire("r2", 0))
	ls.Release("r1")
	require.False(t, ls.IsLocked("r1"))
	require.True(t, ls.IsLocked("r2"))
	ls.Release("r1") // releasing an unheld repo is a no-op
	require.True(t, ls.Acquire("r1", 0))

	// exactly one of many concurrent Acquire calls wins
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ls.Acquire("r3", 0) {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, wins)
}

func TestRepoLockSet_beginFailsWhileMigrating(t *testing.T) {
	var ls repoLockSet
	end, ok := ls.Begin("r1")
	require.True(t, ok)
	end()
	end() // calling end twice must not drive the counter negative

	require.True(t, ls.Acquire("r1", 0), "no in-flight sync: Acquire is immediate")
	_, ok = ls.Begin("r1")
	require.False(t, ok, "Begin during migration must fail")
	end2, ok := ls.Begin("r2")
	require.True(t, ok, "other repos are unaffected")
	end2()
	ls.Release("r1")
	end3, ok := ls.Begin("r1")
	require.True(t, ok)
	end3()
}

func TestRepoLockSet_acquireWaitsForInflight(t *testing.T) {
	var ls repoLockSet
	end, ok := ls.Begin("r1")
	require.True(t, ok)

	got := make(chan bool, 1)
	go func() { got <- ls.Acquire("r1", 5*time.Second) }()

	// The migration mark is set before the wait: new syncs fail at once.
	require.Eventually(t, func() bool { return ls.IsLocked("r1") }, time.Second, time.Millisecond)
	_, ok = ls.Begin("r1")
	require.False(t, ok)
	select {
	case <-got:
		t.Fatal("Acquire returned while a sync was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	end()
	select {
	case v := <-got:
		require.True(t, v)
	case <-time.After(5 * time.Second):
		t.Fatal("Acquire did not return after the in-flight sync ended")
	}
	require.True(t, ls.IsLocked("r1"))
	ls.Release("r1")
}

func TestRepoLockSet_acquireTimesOutAndUnlocks(t *testing.T) {
	var ls repoLockSet
	end, ok := ls.Begin("r1")
	require.True(t, ok)
	defer end()
	start := time.Now()
	require.False(t, ls.Acquire("r1", 30*time.Millisecond))
	require.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond)
	require.False(t, ls.IsLocked("r1"), "a timed-out Acquire must leave the repo unlocked")
	end2, ok := ls.Begin("r1")
	require.True(t, ok, "syncs work again after a timed-out Acquire")
	end2()
}

func TestRepoLockSet_concurrentBeginAcquire(t *testing.T) {
	var ls repoLockSet
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var mu sync.Mutex
	inflightDuringMigration := false
	migrating := false
	active := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				end, ok := ls.Begin("r1")
				if !ok {
					continue
				}
				mu.Lock()
				active++
				if migrating {
					inflightDuringMigration = true
				}
				mu.Unlock()
				mu.Lock()
				active--
				mu.Unlock()
				end()
			}
		}()
	}
	for i := 0; i < 50; i++ {
		if ls.Acquire("r1", time.Second) {
			mu.Lock()
			migrating = true
			if active != 0 {
				inflightDuringMigration = true
			}
			mu.Unlock()
			mu.Lock()
			migrating = false
			mu.Unlock()
			ls.Release("r1")
		}
	}
	close(stop)
	wg.Wait()
	require.False(t, inflightDuringMigration, "a sync ran while the repo was held for migration")
}

// A failed re-read is a server error (500), a missing repo is 404; either
// way the in-flight registration is released.
func TestBeginRepoWrite_lookupFailures(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	deps := &Deps{Store: store.New(d)}
	req := httptest.NewRequest("POST", "/", nil)

	rr := httptest.NewRecorder()
	_, _, ok := beginRepoWrite(rr, req, deps, "brw-missing")
	require.False(t, ok)
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	require.True(t, migratingRepos.Acquire("brw-missing", 0), "registration released on 404")
	migratingRepos.Release("brw-missing")

	require.NoError(t, d.Close())
	rr = httptest.NewRecorder()
	_, _, ok = beginRepoWrite(rr, req, deps, "brw-err")
	require.False(t, ok)
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
	require.True(t, migratingRepos.Acquire("brw-err", 0), "registration released on 500")
	migratingRepos.Release("brw-err")
}
