package contentstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pubobs/backend/internal/model"
	"github.com/pubobs/backend/internal/renderstore"
)

// ErrNotFound is returned for a snapshot, or a path in a snapshot, that
// does not exist.
var ErrNotFound = errors.New("contentstore: not found")

// ErrInvalidPath is returned (wrapped with the path) by Commit for a change
// path that is not a legal repo path. Nothing is written.
var ErrInvalidPath = errors.New("contentstore: invalid path")

// ErrContention is returned (wrapped) when Commit lost the seq race
// maxCASAttempts times in a row.
var ErrContention = errors.New("contentstore: too much contention")

// ErrHistoryBehind is returned (wrapped) by a commit when storage holds two
// or more manifests above the indexed head: the index has lost real history
// (an older database was restored), and writing would destroy it.
var ErrHistoryBehind = errors.New("contentstore: index is behind storage")

// maxCASAttempts bounds how often Commit retries after losing the seq race.
const maxCASAttempts = 5

// listPageSize is the ListSnapshots page size used by DeleteRepo.
const listPageSize = 100

// SnapshotIndex is the snapshot index (repo_snapshots); *store.Store
// satisfies it. The index is the source of truth for which manifests are
// committed: a manifest whose seq is above SnapshotHead is not.
type SnapshotIndex interface {
	SnapshotHead(ctx context.Context, repoID string) (int64, error)
	// AppendSnapshot returns model.ErrSeqTaken if row.Seq already exists.
	AppendSnapshot(ctx context.Context, row model.SnapshotRow) error
	// ListSnapshots returns rows newest first; beforeSeq > 0 pages.
	ListSnapshots(ctx context.Context, repoID string, limit int, beforeSeq int64) ([]model.SnapshotRow, error)
	// RecordChanges replaces seq's changed paths and marks it indexed.
	RecordChanges(ctx context.Context, repoID string, seq int64, changes []model.SnapshotChange) error
	// UnindexedSeqs lists, oldest first, the rows RecordChanges never saw.
	UnindexedSeqs(ctx context.Context, repoID string) ([]int64, error)
	// FileVersions returns the snapshots that changed path, newest first.
	FileVersions(ctx context.Context, repoID, path string, limit int, beforeSeq int64) ([]model.FileVersion, error)
}

// Change is one requested file write or delete. BaseVer is the ver the
// client last saw for Path ("" = the client believes the path is new).
type Change struct {
	Path    string
	Content []byte
	BaseVer string
	Delete  bool
	// Force skips the base-ver check for this change (last writer wins).
	// Writing content identical to the head's is still a no-op, and other
	// changes in the same commit are still checked.
	Force bool
}

// ConflictError lists the paths whose BaseVer did not match the head.
type ConflictError struct {
	Paths []string
}

func (e *ConflictError) Error() string {
	return "contentstore: conflict on " + strings.Join(e.Paths, ", ")
}

type commitOpts struct {
	at         time.Time
	authorName string
}

// CommitOption customises a commit.
type CommitOption func(*commitOpts)

// WithTime sets the snapshot timestamp (manifest created_at and index row).
func WithTime(t time.Time) CommitOption { return func(o *commitOpts) { o.at = t } }

// WithAuthorName sets the display name stored in the manifest's author
// field; the author argument stays the id recorded in the index row.
func WithAuthorName(name string) CommitOption { return func(o *commitOpts) { o.authorName = name } }

// Store is the snapshot store for repo content: content-addressed blobs and
// immutable manifests in a RenderStore, with the head tracked in the index.
//
// Commits to one repo are serialised in-process, across every Store
// instance (the lock registry is package-global, so building a Store per
// call is safe). That lock is what makes the manifest write safe:
// snapshots/<seq>.json has no conditional put, so two writers racing for
// the same seq could otherwise overwrite each other's manifest before the
// index row decides the winner. The ErrSeqTaken retry covers a writer in
// another process only; full safety across processes would need a
// conditional put.
type Store struct {
	io  blobIO
	idx SnapshotIndex

	locks *lockSet
}

// lockSet is a registry of per-repo commit locks.
type lockSet struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newLockSet() *lockSet { return &lockSet{locks: map[string]*sync.Mutex{}} }

func (ls *lockSet) get(repoID string) *sync.Mutex {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	l, ok := ls.locks[repoID]
	if !ok {
		l = &sync.Mutex{}
		ls.locks[repoID] = l
	}
	return l
}

// globalLocks is shared by every Store so that two instances over the same
// repo cannot interleave commits.
var globalLocks = newLockSet()

// New returns a Store writing through blobs (normally an EncryptingStore).
func New(blobs renderstore.RenderStore, idx SnapshotIndex) *Store {
	return &Store{io: blobIO{rs: blobs}, idx: idx, locks: globalLocks}
}

func (s *Store) repoLock(repoID string) *sync.Mutex { return s.locks.get(repoID) }

// commitReq is a commit expressed as a function of the head it applies to,
// so it can be re-evaluated against a fresh head after a lost CAS.
type commitReq struct {
	author, message string
	opts            commitOpts
	// force writes a snapshot even when the files are unchanged.
	force bool
	// apply returns the new file list (sorted, not aliasing head.Files),
	// whether it differs from head, and any conflicting paths.
	apply func(head *Manifest) (files []FileRef, changed bool, conflicts []string)
	// content holds request bytes by sha256, uploaded only when referenced.
	content map[string][]byte
}

// Commit applies changes on top of the head and appends a snapshot,
// returning its seq.
//
// With checkBaseVer, a change is accepted only if the head's ver for its
// path equals BaseVer (absent in head and BaseVer "" = new file). Writing
// content identical to the head's, or deleting an absent path, is a no-op
// and never conflicts. Any conflict fails the whole request with
// *ConflictError and nothing is written. A change with Force skips the
// check (it is applied in apply, so every CAS attempt honours it). If no
// change is effective, the current head seq is returned and no snapshot is
// created.
//
// Blobs are written first, then the manifest, and the index row last, so a
// failure at any step leaves the previous head intact. Orphan blobs may
// remain after a failure, or when a retry (only possible with a writer in
// another process) finds a conflict after blobs were already uploaded.
func (s *Store) Commit(ctx context.Context, repoID string, changes []Change, author, message string, checkBaseVer bool, opts ...CommitOption) (int64, error) {
	type prepared struct {
		Change
		ref FileRef
	}
	content := map[string][]byte{}
	prep := make([]prepared, 0, len(changes))
	seen := make(map[string]bool, len(changes))
	for _, c := range changes {
		if !validPath(c.Path) {
			return 0, fmt.Errorf("%w: %q", ErrInvalidPath, c.Path)
		}
		if seen[c.Path] {
			return 0, fmt.Errorf("contentstore: duplicate path %q", c.Path)
		}
		seen[c.Path] = true
		p := prepared{Change: c}
		if !c.Delete {
			sum := sha256.Sum256(c.Content)
			h := hex.EncodeToString(sum[:])
			p.ref = FileRef{Path: c.Path, SHA256: h, Size: int64(len(c.Content)), Ver: GitBlobSHA(c.Content)}
			content[h] = c.Content
		}
		prep = append(prep, p)
	}

	req := commitReq{
		author:  author,
		message: message,
		content: content,
		apply: func(head *Manifest) ([]FileRef, bool, []string) {
			files := make(map[string]FileRef, len(head.Files)+len(prep))
			for _, f := range head.Files {
				files[f.Path] = f
			}
			changed := false
			var conflicts []string
			for _, p := range prep {
				cur, exists := files[p.Path]
				if p.Delete {
					if !exists {
						continue // already gone: same outcome, no-op
					}
					if checkBaseVer && !p.Force && cur.Ver != p.BaseVer {
						conflicts = append(conflicts, p.Path)
						continue
					}
					delete(files, p.Path)
					changed = true
					continue
				}
				if exists && cur.Ver == p.ref.Ver && cur.SHA256 == p.ref.SHA256 {
					continue // identical content: no-op, never a conflict
				}
				if checkBaseVer && !p.Force {
					want := ""
					if exists {
						want = cur.Ver
					}
					if p.BaseVer != want {
						conflicts = append(conflicts, p.Path)
						continue
					}
				}
				files[p.Path] = p.ref
				changed = true
			}
			out := make([]FileRef, 0, len(files))
			for _, f := range files {
				out = append(out, f)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
			sort.Strings(conflicts)
			return out, changed, conflicts
		},
	}
	for _, o := range opts {
		o(&req.opts)
	}
	return s.commit(ctx, repoID, req)
}

func (s *Store) commit(ctx context.Context, repoID string, req commitReq) (int64, error) {
	l := s.repoLock(repoID)
	l.Lock()
	defer l.Unlock()

	at := req.opts.at
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC()
	displayAuthor := req.author
	if req.opts.authorName != "" {
		displayAuthor = req.opts.authorName
	}
	uploaded := map[string]bool{}

	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		headSeq, err := s.idx.SnapshotHead(ctx, repoID)
		if err != nil {
			return 0, err
		}
		head, err := s.manifestAt(repoID, headSeq)
		if err != nil {
			return 0, err
		}
		files, changed, conflicts := req.apply(head)
		if len(conflicts) > 0 {
			return 0, &ConflictError{Paths: conflicts}
		}
		if !changed && !req.force {
			return headSeq, nil
		}

		for _, f := range files {
			data, ok := req.content[f.SHA256]
			if !ok || uploaded[f.SHA256] {
				continue
			}
			if _, err := s.io.putBlob(repoID, data); err != nil {
				return 0, fmt.Errorf("contentstore: write blob: %w", err)
			}
			uploaded[f.SHA256] = true
		}

		seq := headSeq + 1
		m := &Manifest{Seq: seq, Parent: headSeq, Author: displayAuthor, Message: req.message, CreatedAt: at, Files: files}
		retry, err := s.writeNewManifest(ctx, repoID, m)
		if err != nil {
			return 0, err
		}
		if retry {
			continue
		}

		err = s.idx.AppendSnapshot(ctx, model.SnapshotRow{
			RepoID: repoID, Seq: seq, ParentSeq: headSeq, AuthorUserID: req.author,
			Message: req.message, FileCount: len(files), CreatedAt: at,
		})
		if errors.Is(err, model.ErrSeqTaken) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("contentstore: append snapshot: %w", err)
		}
		// The snapshot is committed: a history index failure must not fail
		// it. The row stays unindexed and the next history request retries.
		if err := s.idx.RecordChanges(ctx, repoID, seq, diffFiles(head.Files, files)); err != nil {
			log.Printf("[pubobs] index snapshot %d of %s: %v", seq, repoID, err)
		}
		return seq, nil
	}
	return 0, fmt.Errorf("%w: commit to %s lost the head race %d times", ErrContention, repoID, maxCASAttempts)
}

// writeNewManifest writes m for a seq the caller believes is uncommitted.
// If a different manifest is already there, the index decides: if the seq
// is now committed another writer won (retry=true); otherwise the existing
// manifest is an orphan from a failed commit and is replaced.
//
// The orphan-replace path is unsafe across processes: two processes can
// both see the orphan and overwrite each other's manifest before the index
// row decides the winner. Making it safe would need a conditional put or a
// nonce-bearing manifest key. Until then, running more than one server
// process against one repo is unsupported.
func (s *Store) writeNewManifest(ctx context.Context, repoID string, m *Manifest) (retry bool, err error) {
	err = s.io.putManifest(repoID, m)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, errManifestExists) {
		return false, fmt.Errorf("contentstore: write manifest: %w", err)
	}
	head, herr := s.idx.SnapshotHead(ctx, repoID)
	if herr != nil {
		return false, herr
	}
	if head >= m.Seq {
		return true, nil
	}
	// One manifest above the head is a failed commit's leftover; two are not.
	switch _, err := s.io.getManifest(repoID, m.Seq+1); {
	case err == nil:
		return false, fmt.Errorf("%w: %s at snapshot %d", ErrHistoryBehind, repoID, head)
	case !errors.Is(err, ErrNotFound):
		return false, fmt.Errorf("contentstore: check for newer manifests: %w", err)
	}
	if err := s.io.writeManifest(repoID, m); err != nil {
		return false, fmt.Errorf("contentstore: write manifest: %w", err)
	}
	return false, nil
}

// manifestAt loads the manifest for an indexed seq; seq 0 is the empty repo.
func (s *Store) manifestAt(repoID string, seq int64) (*Manifest, error) {
	if seq == 0 {
		return &Manifest{Files: []FileRef{}}, nil
	}
	return s.io.getManifest(repoID, seq)
}

// Head returns the head manifest, or an empty manifest with Seq 0.
func (s *Store) Head(ctx context.Context, repoID string) (*Manifest, error) {
	headSeq, err := s.idx.SnapshotHead(ctx, repoID)
	if err != nil {
		return nil, err
	}
	return s.manifestAt(repoID, headSeq)
}

// Manifest returns committed snapshot seq; ErrNotFound if it is not in the
// index range (an unindexed manifest is never served).
func (s *Store) Manifest(ctx context.Context, repoID string, seq int64) (*Manifest, error) {
	headSeq, err := s.idx.SnapshotHead(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if seq < 1 || seq > headSeq {
		return nil, fmt.Errorf("%w: snapshot %d", ErrNotFound, seq)
	}
	return s.io.getManifest(repoID, seq)
}

// ReadFile returns path's content and ref at snapshot seq (0 = head).
func (s *Store) ReadFile(ctx context.Context, repoID string, seq int64, path string) ([]byte, FileRef, error) {
	var m *Manifest
	var err error
	if seq == 0 {
		m, err = s.Head(ctx, repoID)
	} else {
		m, err = s.Manifest(ctx, repoID, seq)
	}
	if err != nil {
		return nil, FileRef{}, err
	}
	ref, ok := m.Find(path)
	if !ok {
		return nil, FileRef{}, fmt.Errorf("%w: %s at snapshot %d", ErrNotFound, path, m.Seq)
	}
	data, err := s.io.getBlob(repoID, ref.SHA256)
	if err != nil {
		return nil, FileRef{}, err
	}
	return data, ref, nil
}

// Restore writes a new snapshot whose content is snapshot seq's: the whole
// repo when path is "", otherwise just path (other files keep their head
// state). It always creates a new snapshot, keeping history linear.
func (s *Store) Restore(ctx context.Context, repoID string, seq int64, path, author string) (int64, error) {
	src, err := s.Manifest(ctx, repoID, seq)
	if err != nil {
		return 0, err
	}
	req := commitReq{author: author, force: true}
	if path == "" {
		req.message = fmt.Sprintf("Restore snapshot %d", seq)
		req.apply = func(*Manifest) ([]FileRef, bool, []string) {
			return append([]FileRef{}, src.Files...), true, nil
		}
	} else {
		ref, ok := src.Find(path)
		if !ok {
			return 0, fmt.Errorf("%w: %s at snapshot %d", ErrNotFound, path, seq)
		}
		req.message = fmt.Sprintf("Restore %s from snapshot %d", path, seq)
		req.apply = func(head *Manifest) ([]FileRef, bool, []string) {
			out := make([]FileRef, 0, len(head.Files)+1)
			for _, f := range head.Files {
				if f.Path != path {
					out = append(out, f)
				}
			}
			out = append(out, ref)
			sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
			return out, true, nil
		}
	}
	return s.commit(ctx, repoID, req)
}

// DeleteRepo deletes every blob referenced by any indexed manifest (plus an
// orphan manifest at head+1, if one was left by a failed commit), then the
// manifests. Blobs go first so an interrupted delete can be re-run: the
// manifests still enumerate what is left. Index rows are not touched.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	l := s.repoLock(repoID)
	l.Lock()
	defer l.Unlock()

	headSeq, err := s.idx.SnapshotHead(ctx, repoID)
	if err != nil {
		return err
	}
	seqs := []int64{headSeq + 1}
	for before := int64(0); ; {
		rows, err := s.idx.ListSnapshots(ctx, repoID, listPageSize, before)
		if err != nil {
			return err
		}
		for _, r := range rows {
			seqs = append(seqs, r.Seq)
		}
		if len(rows) < listPageSize {
			break
		}
		before = rows[len(rows)-1].Seq
	}

	blobs := map[string]bool{}
	var manifests []int64
	for _, seq := range seqs {
		m, err := s.io.getManifest(repoID, seq)
		if errors.Is(err, ErrNotFound) {
			continue // never written, or removed by an earlier delete
		}
		if err != nil {
			return err
		}
		manifests = append(manifests, seq)
		for _, f := range m.Files {
			blobs[f.SHA256] = true
		}
	}
	for h := range blobs {
		if err := s.io.deleteBlob(repoID, h); err != nil {
			return err
		}
	}
	for _, seq := range manifests {
		if err := s.io.deleteManifest(repoID, seq); err != nil {
			return err
		}
	}
	return nil
}
