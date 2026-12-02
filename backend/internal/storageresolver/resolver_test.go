// backend/internal/storageresolver/resolver_test.go
package storageresolver_test

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pubobs/backend/internal/db"
	"github.com/pubobs/backend/internal/model"
	"github.com/pubobs/backend/internal/renderstore"
	"github.com/pubobs/backend/internal/storageresolver"
	"github.com/pubobs/backend/internal/store"
	"github.com/stretchr/testify/require"
)

func newKey(t *testing.T) []byte {
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return k
}

func TestResolver_localWhenNoDestination(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	defer d.Close()
	st := store.New(d)
	ctx := context.Background()
	_, err = st.CreateRepo(ctx, "r1", "R1", "https://x/r1.git", "", "main")
	require.NoError(t, err)

	r, err := storageresolver.New(st, t.TempDir(), t.TempDir(), t.TempDir(), newKey(t))
	require.NoError(t, err)

	rs, err := r.RenderStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, isLocal := rs.(*renderstore.LocalRenderStore)
	require.True(t, isLocal, "repo with no destination resolves to the local store")

	as, err := r.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, isEnc := as.(*renderstore.EncryptingStore)
	require.True(t, isEnc, "asset store is always EncryptingStore-wrapped")
}

// TestResolver_assetStorePlainVsEncrypting guards the highest-stakes invariant
// of the feature: AssetStoreFor returns an EncryptingStore (so assets are
// encrypted at rest) while PlainAssetStoreFor returns the un-wrapped base store
// (so migration copies ciphertext verbatim, never double-encrypting).
func TestResolver_assetStorePlainVsEncrypting(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	defer d.Close()
	st := store.New(d)
	ctx := context.Background()
	_, err = st.CreateRepo(ctx, "r1", "R1", "https://x/r1.git", "", "main")
	require.NoError(t, err)

	r, err := storageresolver.New(st, t.TempDir(), t.TempDir(), t.TempDir(), newKey(t))
	require.NoError(t, err)

	as, err := r.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, isEnc := as.(*renderstore.EncryptingStore)
	require.True(t, isEnc, "AssetStoreFor must return an EncryptingStore")

	plain, err := r.PlainAssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, plainIsEnc := plain.(*renderstore.EncryptingStore)
	require.False(t, plainIsEnc, "PlainAssetStoreFor must NOT be an EncryptingStore")
	_, isLocal := plain.(*renderstore.LocalRenderStore)
	require.True(t, isLocal, "PlainAssetStoreFor for local resolves to LocalRenderStore")
}

func TestResolver_usesDestinationAfterRebuild(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	defer d.Close()
	st := store.New(d)
	ctx := context.Background()
	_, err = st.CreateRepo(ctx, "r1", "R1", "https://x/r1.git", "", "main")
	require.NoError(t, err)

	r, err := storageresolver.New(st, t.TempDir(), t.TempDir(), t.TempDir(), newKey(t))
	require.NoError(t, err)

	// Add a destination + assign the repo, then rebuild.
	require.NoError(t, st.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "d1", Name: "arch", S3Endpoint: "localhost:9000", S3Bucket: "b",
		S3AccessKey: "ak", S3SecretKey: "sk", S3Region: "us-east-1", S3UseSSL: false,
	}))
	destID := "d1"
	require.NoError(t, st.SetRepoStorageDestination(ctx, "r1", &destID))
	require.NoError(t, r.Rebuild(ctx))

	rs, err := r.RenderStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, isS3 := rs.(*renderstore.S3RenderStore)
	require.True(t, isS3, "repo assigned to an S3 destination resolves to an S3 store")
}

func TestResolver_contentStoreFor_localAndDestination(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	defer d.Close()
	st := store.New(d)
	ctx := context.Background()
	_, err = st.CreateRepo(ctx, "r1", "R1", "https://x/r1.git", "", "main")
	require.NoError(t, err)

	contentDir := t.TempDir()
	r, err := storageresolver.New(st, t.TempDir(), t.TempDir(), contentDir, newKey(t))
	require.NoError(t, err)

	cs, err := r.ContentStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, isEnc := cs.(*renderstore.EncryptingStore)
	require.True(t, isEnc, "content store is EncryptingStore-wrapped")

	secret := "plaintext-secret-content"
	require.NoError(t, cs.Write("r1", "blobs/abc", []byte(secret)))
	got, err := cs.Read("r1", "blobs/abc")
	require.NoError(t, err)
	require.Equal(t, secret, string(got))

	// Local fallback writes under the content dir, as ciphertext.
	var files []string
	require.NoError(t, filepath.Walk(contentDir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			files = append(files, p)
		}
		return err
	}))
	require.Len(t, files, 1)
	raw, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.False(t, strings.Contains(string(raw), secret), "values at rest are ciphertext")

	// With a destination, it resolves to an encrypting store over S3.
	require.NoError(t, st.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "d1", Name: "arch", S3Endpoint: "localhost:9000", S3Bucket: "b",
		S3AccessKey: "ak", S3SecretKey: "sk", S3Region: "us-east-1", S3UseSSL: false,
	}))
	destID := "d1"
	require.NoError(t, st.SetRepoStorageDestination(ctx, "r1", &destID))
	require.NoError(t, r.Rebuild(ctx))
	cs2, err := r.ContentStoreFor(ctx, "r1")
	require.NoError(t, err)
	_, isEnc = cs2.(*renderstore.EncryptingStore)
	require.True(t, isEnc)
	require.NotSame(t, cs, cs2, "destination store differs from the local one")

	as2, err := r.AssetStoreFor(ctx, "r1")
	require.NoError(t, err)
	require.NotSame(t, as2, cs2, "content store must not be the asset store")

	plain, ok := storageresolver.ContentPlainForDestination(r, &destID).(*renderstore.S3RenderStore)
	require.True(t, ok, "destination content store wraps an S3 store")
	require.Equal(t, "content/r1/x.enc", plain.ObjectKey("r1", "x"), "S3 key prefix is content/")
	// Local content store is distinct from the destination's.
	require.NotSame(t, storageresolver.ContentPlainForDestination(r, nil), storageresolver.ContentPlainForDestination(r, &destID))
}

func TestResolver_deletedRepoIsAnErrorNotAPanic(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	defer d.Close()
	st := store.New(d)
	r, err := storageresolver.New(st, t.TempDir(), t.TempDir(), t.TempDir(), newKey(t))
	require.NoError(t, err)
	ctx := context.Background()

	_, err = r.ContentStoreFor(ctx, "gone")
	require.ErrorContains(t, err, "gone")
	_, err = r.RenderStoreFor(ctx, "gone")
	require.Error(t, err)
	_, err = r.AssetStoreFor(ctx, "gone")
	require.Error(t, err)
	_, err = r.PlainAssetStoreFor(ctx, "gone")
	require.Error(t, err)
}

// Content is a repo's only copy, so unlike renders and assets (re-creatable)
// it must never silently fall back to local when the assigned destination is
// missing from the resolver's map.
func TestResolver_contentStoreFor_failsClosedOnMissingDestination(t *testing.T) {
	d, err := db.Open(":memory:")
	require.NoError(t, err)
	defer d.Close()
	st := store.New(d)
	ctx := context.Background()
	_, err = st.CreateRepo(ctx, "r1", "R1", "", "", "main")
	require.NoError(t, err)
	require.NoError(t, st.CreateStorageDestination(ctx, &model.StorageDestination{
		ID: "gone", Name: "gone", S3Endpoint: "127.0.0.1:1", S3Bucket: "b", S3Region: "us-east-1",
	}))
	gone := "gone"
	require.NoError(t, st.SetRepoStorageDestination(ctx, "r1", &gone))

	r, err := storageresolver.New(st, t.TempDir(), t.TempDir(), t.TempDir(), newKey(t))
	require.NoError(t, err)
	storageresolver.DropDestinationForTest(r, "gone")

	_, err = r.ContentStoreFor(ctx, "r1")
	require.Error(t, err, "content must not fall back to local")

	// Renders/assets keep the local fallback.
	_, err = r.RenderStoreFor(ctx, "r1")
	require.NoError(t, err)
}
