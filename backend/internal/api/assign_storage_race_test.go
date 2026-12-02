package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/model"
	"github.com/stretchr/testify/require"
)

func newAssignRaceDeps(t *testing.T) *api.Deps {
	deps := newNativeDeps(t)
	ctx := context.Background()
	deps.Store.UpsertUser(ctx, "admin1", "admin@x.com", "Admin")
	require.NoError(t, deps.Store.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "d1", Name: "d1", S3Endpoint: "127.0.0.1:1", S3Bucket: "b", S3Region: "us-east-1",
	}))
	deps.Resolver = newTestResolver(t, deps)
	return deps
}

// A first native commit in flight (its blobs still uploading to the current
// destination) must not be stranded by a concurrent assignment: the
// assignment waits for it to drain, then sees head > 0 and refuses.
func TestAssignRepoStorage_waitsForInflightFirstCommit(t *testing.T) {
	deps := newAssignRaceDeps(t)
	end, ok := api.MigratingRepos.Begin("r1") // the first sync, mid-upload
	require.True(t, ok)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- adminDo(t, deps, "PUT", "/api/admin/repos/r1/storage", `{"storage_destination_id":"d1"}`)
	}()
	select {
	case rr := <-done:
		end()
		t.Fatalf("assignment did not wait for the in-flight commit: %d %s", rr.Code, rr.Body.String())
	case <-time.After(200 * time.Millisecond):
	}

	nativeCommit(t, deps, contentstore.Change{Path: "a.md", Content: []byte("first")}) // lands locally
	end()

	rr := <-done
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	repo, err := deps.Store.GetRepo(context.Background(), "r1")
	require.NoError(t, err)
	require.Nil(t, repo.StorageDestinationID, "the destination still points where seq 1 lives")
	require.False(t, api.MigratingRepos.IsLocked("r1"), "the lock is released")
}

// A write that does not drain in time makes the assignment fail cleanly.
func TestAssignRepoStorage_busyWhenWritesDoNotDrain(t *testing.T) {
	deps := newAssignRaceDeps(t)
	defer api.SetAssignStorageLockWait(50 * time.Millisecond)()
	end, ok := api.MigratingRepos.Begin("r1")
	require.True(t, ok)
	defer end()

	rr := adminDo(t, deps, "PUT", "/api/admin/repos/r1/storage", `{"storage_destination_id":"d1"}`)
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	repo, err := deps.Store.GetRepo(context.Background(), "r1")
	require.NoError(t, err)
	require.Nil(t, repo.StorageDestinationID)
	require.False(t, api.MigratingRepos.IsLocked("r1"))
}
