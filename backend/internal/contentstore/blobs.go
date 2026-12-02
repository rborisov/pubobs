package contentstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	existing, err := b.rs.Read(repoID, key)
	if err != nil {
		return "", err
	}
	if existing != nil {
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

func (b *blobIO) putManifest(repoID string, m *Manifest) error {
	key, err := manifestKey(m.Seq)
	if err != nil {
		return err
	}
	m.sortFiles()
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return b.rs.Write(repoID, key, data)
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
		return nil, fmt.Errorf("contentstore: manifest %d not found", seq)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	m.sortFiles()
	return &m, nil
}
