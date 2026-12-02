package contentstore

import (
	"sort"
	"time"
)

// FileRef points a path at a content-addressed blob.
type FileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Ver    string `json:"ver"`
}

// Manifest is one immutable snapshot of a repo; Files is sorted by path.
type Manifest struct {
	Seq       int64     `json:"seq"`
	Parent    int64     `json:"parent"`
	Author    string    `json:"author"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
	Files     []FileRef `json:"files"`
}

// Find returns the FileRef for path.
func (m *Manifest) Find(path string) (FileRef, bool) {
	i := sort.Search(len(m.Files), func(i int) bool { return m.Files[i].Path >= path })
	if i < len(m.Files) && m.Files[i].Path == path {
		return m.Files[i], true
	}
	return FileRef{}, false
}

func (m *Manifest) sortFiles() {
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
}
