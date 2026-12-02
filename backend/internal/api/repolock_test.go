package api

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepoLockSet(t *testing.T) {
	var ls repoLockSet
	require.False(t, ls.IsLocked("r1"))
	require.True(t, ls.Lock("r1"))
	require.True(t, ls.IsLocked("r1"))
	require.False(t, ls.Lock("r1"), "second Lock on a held repo must fail")
	require.False(t, ls.IsLocked("r2"), "locks are per repo")
	require.True(t, ls.Lock("r2"))
	ls.Unlock("r1")
	require.False(t, ls.IsLocked("r1"))
	require.True(t, ls.IsLocked("r2"))
	ls.Unlock("r1") // unlocking an unheld repo is a no-op
	require.True(t, ls.Lock("r1"))

	// exactly one of many concurrent Lock calls wins
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ls.Lock("r3") {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, wins)
}
