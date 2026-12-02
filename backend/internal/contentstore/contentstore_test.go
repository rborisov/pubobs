package contentstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/renderstore"
)

func TestGitBlobSHA_matchesGit(t *testing.T) {
	if got := GitBlobSHA([]byte("hello\n")); got != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Fatalf("hello: %s", got)
	}
	if got := GitBlobSHA(nil); got != "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391" {
		t.Fatalf("empty: %s", got)
	}
}

func newTestIO(t *testing.T) (*blobIO, renderstore.RenderStore) {
	t.Helper()
	inner := renderstore.NewLocal(t.TempDir())
	enc, err := renderstore.NewEncryptingStore(inner, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return &blobIO{rs: enc}, inner
}

func TestBlobIO_roundTripAndEncrypted(t *testing.T) {
	b, inner := newTestIO(t)
	content := []byte("secret note body")
	sum := sha256.Sum256(content)
	want := hex.EncodeToString(sum[:])

	h, err := b.putBlob("r1", content)
	if err != nil || h != want {
		t.Fatalf("putBlob = %q, %v", h, err)
	}
	got, err := b.getBlob("r1", h)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("getBlob = %q, %v", got, err)
	}
	raw, err := inner.Read("r1", "blobs/"+h)
	if err != nil || raw == nil || bytes.Equal(raw, content) {
		t.Fatalf("raw not encrypted: %v", err)
	}
	// dedupe: second put must not rewrite (ciphertext nonce would differ)
	if _, err := b.putBlob("r1", content); err != nil {
		t.Fatal(err)
	}
	raw2, _ := inner.Read("r1", "blobs/"+h)
	if !bytes.Equal(raw, raw2) {
		t.Fatal("identical content was stored twice")
	}
	if _, err := b.getBlob("r1", strings.Repeat("a", 64)); err == nil {
		t.Fatal("missing blob should error")
	}
}

func TestManifest_roundTripSorted(t *testing.T) {
	b, _ := newTestIO(t)
	m := &Manifest{Seq: 3, Parent: 2, Author: "a", Message: "msg",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Files:     []FileRef{{Path: "b.md", SHA256: "x", Size: 1, Ver: "v1"}, {Path: "a.md", SHA256: "y", Size: 2, Ver: "v2"}}}
	if err := b.putManifest("r1", m); err != nil {
		t.Fatal(err)
	}
	got, err := b.getManifest("r1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got.Seq != 3 || got.Parent != 2 || got.Author != "a" || got.Message != "msg" || !got.CreatedAt.Equal(m.CreatedAt) {
		t.Fatalf("got %+v", got)
	}
	if got.Files[0].Path != "a.md" || got.Files[1].Path != "b.md" {
		t.Fatalf("not sorted: %+v", got.Files)
	}
	if f, ok := got.Find("b.md"); !ok || f.Ver != "v1" {
		t.Fatalf("Find: %+v %v", f, ok)
	}
	if _, ok := got.Find("zzz"); ok {
		t.Fatal("Find found missing")
	}
	if _, err := b.getManifest("r1", 99); err == nil {
		t.Fatal("missing manifest should error")
	}
}

func TestBlobIO_rejectsBadKeys(t *testing.T) {
	b, _ := newTestIO(t)
	for _, h := range []string{"", "../x", strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("g", 64), "a/../" + strings.Repeat("a", 59)} {
		if _, err := b.getBlob("r1", h); err == nil {
			t.Errorf("getBlob accepted %q", h)
		}
	}
	if err := b.putManifest("r1", &Manifest{Seq: 0}); err == nil {
		t.Error("putManifest accepted seq 0")
	}
	if _, err := b.getManifest("r1", -1); err == nil {
		t.Error("getManifest accepted seq -1")
	}
}
