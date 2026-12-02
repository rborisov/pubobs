package contentstore

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"strings"
)

// safeZipName reports whether p can be used verbatim as a zip entry name:
// relative, forward-slash separated, with no empty, "." or ".." segments.
func safeZipName(p string) bool { return validPath(p) }

// validPath reports whether p is a legal repo path: relative, slash-separated,
// no NUL or backslash, and no empty, "." or ".." segments. Commit enforces it
// so nothing Export could not stream is ever stored.
func validPath(p string) bool { return ValidPath(p) }

// ValidPath reports whether Commit would accept p as a repo path (see
// validPath). Callers that must report every bad path up front, rather than
// Commit's first one, check with it.
func ValidPath(p string) bool {
	if p == "" || strings.ContainsAny(p, "\\\x00\r\n") || strings.HasPrefix(p, "/") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Export streams snapshot seq (0 = head) to w as a zip with one entry per
// file, named by repo path. Blobs are read and written one at a time, so the
// archive is never held in memory. Unknown seq yields ErrNotFound; a path
// that is unsafe as a zip entry name aborts the export (checked before
// anything is written).
func (s *Store) Export(ctx context.Context, repoID string, seq int64, w io.Writer) error {
	var m *Manifest
	var err error
	if seq == 0 {
		m, err = s.Head(ctx, repoID)
	} else {
		m, err = s.Manifest(ctx, repoID, seq)
	}
	if err != nil {
		return err
	}
	for _, f := range m.Files {
		if !safeZipName(f.Path) {
			return fmt.Errorf("contentstore: unsafe path %q in snapshot %d", f.Path, m.Seq)
		}
	}
	zw := zip.NewWriter(w)
	for _, f := range m.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := s.io.getBlob(repoID, f.SHA256)
		if err != nil {
			return err
		}
		hdr := &zip.FileHeader{Name: f.Path, Method: zip.Deflate, Modified: m.CreatedAt}
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		if _, err := fw.Write(data); err != nil {
			return err
		}
	}
	return zw.Close()
}
