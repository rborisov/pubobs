package contentstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/pubobs/backend/internal/renderstore"
)

// blobIO reads and writes blobs and manifests through a RenderStore
// (normally an EncryptingStore). Keys are built only from a validated
// sha256 hex string or an integer seq.
type blobIO struct {
	rs renderstore.RenderStore
}

func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func blobKey(sha string) (string, error) {
	if !validSHA256(sha) {
		return "", fmt.Errorf("contentstore: invalid blob hash %q", sha)
	}
	return "blobs/" + sha, nil
}

func manifestKey(seq int64) (string, error) {
	if seq < 1 {
		return "", fmt.Errorf("contentstore: invalid manifest seq %d", seq)
	}
	return "snapshots/" + strconv.FormatInt(seq, 10) + ".json", nil
}

// putBlob stores content under its sha256, skipping the write if present.
func (b *blobIO) putBlob(repoID string, content []byte) (string, error) {
	sum := sha256.Sum256(content)
	h := hex.EncodeToString(sum[:])
	key, err := blobKey(h)
	if err != nil {
		return "", err
	}
	// Skip the write only when the stored blob reads back intact. A read or
	// decrypt error means it cannot be trusted, so it is rewritten.
	if existing, err := b.rs.Read(repoID, key); err == nil && existing != nil {
		return h, nil
	}
	if err := b.rs.Write(repoID, key, content); err != nil {
		return "", err
	}
	return h, nil
}

func (b *blobIO) getBlob(repoID, sha string) ([]byte, error) {
	key, err := blobKey(sha)
	if err != nil {
		return nil, err
	}
	data, err := b.rs.Read(repoID, key)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("contentstore: blob %s not found", sha)
	}
	return data, nil
}

// errManifestExists is returned by putManifest when a different manifest
// is already stored at that seq (or the stored one cannot be read).
var errManifestExists = errors.New("contentstore: a different manifest exists at this seq")

// marshalManifest encodes m with Files sorted and never null, without
// touching the caller's slice.
func marshalManifest(m *Manifest) ([]byte, error) {
	cp := *m
	cp.Files = append([]FileRef{}, m.Files...)
	cp.sortFiles()
	return json.Marshal(&cp)
}

// putManifest writes m at snapshots/<seq>.json but never silently replaces
// a different snapshot: if a manifest already exists at that seq it
// succeeds only when the stored bytes equal what would be written (an
// idempotent retry) and otherwise returns errManifestExists. A stored
// manifest that cannot be read also yields errManifestExists. Replacing an
// unindexed (orphan) manifest is the caller's decision, via writeManifest.
func (b *blobIO) putManifest(repoID string, m *Manifest) error {
	key, err := manifestKey(m.Seq)
	if err != nil {
		return err
	}
	data, err := marshalManifest(m)
	if err != nil {
		return err
	}
	existing, err := b.rs.Read(repoID, key)
	if err != nil {
		return fmt.Errorf("%w (seq %d unreadable: %v)", errManifestExists, m.Seq, err)
	}
	if existing != nil {
		if bytes.Equal(existing, data) {
			return nil
		}
		return fmt.Errorf("%w (seq %d)", errManifestExists, m.Seq)
	}
	return b.rs.Write(repoID, key, data)
}

// writeManifest writes m unconditionally. Only for replacing a manifest the
// index proves is uncommitted.
func (b *blobIO) writeManifest(repoID string, m *Manifest) error {
	key, err := manifestKey(m.Seq)
	if err != nil {
		return err
	}
	data, err := marshalManifest(m)
	if err != nil {
		return err
	}
	return b.rs.Write(repoID, key, data)
}

func (b *blobIO) deleteManifest(repoID string, seq int64) error {
	key, err := manifestKey(seq)
	if err != nil {
		return err
	}
	return b.rs.Delete(repoID, key)
}

func (b *blobIO) deleteBlob(repoID, sha string) error {
	key, err := blobKey(sha)
	if err != nil {
		return err
	}
	return b.rs.Delete(repoID, key)
}

func (b *blobIO) getManifest(repoID string, seq int64) (*Manifest, error) {
	key, err := manifestKey(seq)
	if err != nil {
		return nil, err
	}
	data, err := b.rs.Read(repoID, key)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("%w: manifest %d", ErrNotFound, seq)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Files == nil {
		m.Files = []FileRef{}
	}
	m.sortFiles()
	return &m, nil
}
