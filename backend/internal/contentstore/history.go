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

// RebuildResult counts what a Rebuild did.
type RebuildResult struct {
	Read     int `json:"read"`     // manifests found in storage
	Restored int `json:"restored"` // index rows recreated
}

// rebuildMisses is how many absent manifests in a row, above the head, end
// the walk.
const rebuildMisses = 5

// Rebuild recreates the index from the stored manifests: missing snapshot
// rows and the changed paths of every indexed snapshot. Gaps at or below the
// head are always filled. Above it, two or more manifests are lost history
// and are adopted; a single one may be a failed commit and is left alone.
// With no rows at all, everything is taken.
func (s *Store) Rebuild(ctx context.Context, repoID string) (RebuildResult, error) {
	var res RebuildResult
	l := s.repoLock(repoID)
	l.Lock()
	defer l.Unlock()

	head, err := s.idx.SnapshotHead(ctx, repoID)
	if err != nil {
		return res, err
	}
	rows, err := s.idx.ListSnapshots(ctx, repoID, 0, 0)
	if err != nil {
		return res, err
	}
	have := make(map[int64]bool, len(rows))
	for _, r := range rows {
		have[r.Seq] = true
	}

	var prev *Manifest
	index := func(m *Manifest) error {
		if !have[m.Seq] {
			err := s.idx.AppendSnapshot(ctx, model.SnapshotRow{
				RepoID: repoID, Seq: m.Seq, ParentSeq: m.Parent, AuthorUserID: m.Author,
				Message: m.Message, FileCount: len(m.Files), CreatedAt: m.CreatedAt,
			})
			switch {
			case err == nil:
				res.Restored++
			case !errors.Is(err, model.ErrSeqTaken):
				return err
			}
		}
		parent := prev
		if parent == nil || parent.Seq != m.Parent {
			p, err := s.manifestAt(repoID, m.Parent)
			if errors.Is(err, ErrNotFound) {
				return nil // unknown parent: stays unindexed
			}
			if err != nil {
				return err
			}
			parent = p
		}
		prev = m
		return s.idx.RecordChanges(ctx, repoID, m.Seq, diffFiles(parent.Files, m.Files))
	}

	var first *Manifest // the only manifest seen above the head, so far
	above, misses := 0, 0
	for seq := int64(1); seq <= head || misses < rebuildMisses; seq++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		m, err := s.io.getManifest(repoID, seq)
		if errors.Is(err, ErrNotFound) {
			misses++
			continue
		}
		if err != nil {
			return res, err
		}
		misses = 0
		res.Read++
		if head > 0 && seq > head {
			above++
			if above == 1 {
				first = m
				continue
			}
			if above == 2 {
				if err := index(first); err != nil {
					return res, err
				}
			}
		}
		if err := index(m); err != nil {
			return res, err
		}
	}
	return res, nil
}
