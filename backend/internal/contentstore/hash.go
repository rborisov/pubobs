// Package contentstore is the S3-backed snapshot store for repo content.
package contentstore

import (
	"crypto/sha1" //nolint:gosec // git blob ids are SHA-1 by definition
	"encoding/hex"
	"fmt"
)

// GitBlobSHA returns the git blob object id of content:
// sha1("blob <len>\0" + content).
func GitBlobSHA(content []byte) string {
	h := sha1.New() //nolint:gosec
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}
