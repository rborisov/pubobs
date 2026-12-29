package contentstore

import (
	"context"
	"errors"

	"github.com/pubobs/backend/internal/model"
)

// diffFiles lists the paths whose content differs between two file lists.
func diffFiles(before, after []FileRef) []model.SnapshotChange {
	old := make(map[string]string, len(before))
	for _, f := range before {
		old[f.Path] = f.Ver
	}
	var out []model.SnapshotChange
	for _, f := range after {
		ver, existed := old[f.Path]
		delete(old, f.Path)
		switch {
		case !existed:
			out = append(out, model.SnapshotChange{Path: f.Path, Kind: "added"})
		case ver != f.Ver:
			out = append(out, model.SnapshotChange{Path: f.Path, Kind: "modified"})
		}
	}
	for path := range old {
		out = append(out, model.SnapshotChange{Path: path, Kind: "deleted"})
	}
	return out
}

// IndexPending indexes every snapshot not yet in the history index. One whose
// manifest (or parent's) is missing is left unindexed.
func (s *Store) IndexPending(ctx context.Context, repoID string) error {
	seqs, err := s.idx.UnindexedSeqs(ctx, repoID)
	if err != nil {
		return err
	}
	var prev *Manifest // the manifest last read: usually the next one's parent
	for _, seq := range seqs {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, err := s.io.getManifest(repoID, seq)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		parent := prev
		if parent == nil || parent.Seq != m.Parent {
			parent, err = s.manifestAt(repoID, m.Parent)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if err := s.idx.RecordChanges(ctx, repoID, seq, diffFiles(parent.Files, m.Files)); err != nil {
			return err
		}
		prev = m
	}
	return nil
}
