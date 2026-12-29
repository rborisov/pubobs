package contentstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pubobs/backend/internal/model"
	"github.com/pubobs/backend/internal/renderstore"
)

// fakeIndex is a map-backed SnapshotIndex. beforeAppend, if set, runs
// before every AppendSnapshot (outside the index lock) so tests can inject
// a competing writer.
type fakeIndex struct {
	mu           sync.Mutex
	rows         map[string]map[int64]model.SnapshotRow
	appendErr    func(model.SnapshotRow) error
	beforeAppend func(row model.SnapshotRow)
	afterHead    func()

	changes   map[string]map[int64][]model.SnapshotChange // present = indexed
	recordErr error
}

func newFakeIndex() *fakeIndex {
	return &fakeIndex{rows: map[string]map[int64]model.SnapshotRow{}}
}

func (f *fakeIndex) SnapshotHead(_ context.Context, repoID string) (int64, error) {
	f.mu.Lock()
	var head int64
	for s := range f.rows[repoID] {
		if s > head {
			head = s
		}
	}
	f.mu.Unlock()
	if hook := f.afterHead; hook != nil {
		hook()
	}
	return head, nil
}

func (f *fakeIndex) AppendSnapshot(_ context.Context, row model.SnapshotRow) error {
	if hook := f.beforeAppend; hook != nil {
		hook(row)
	}
	if fail := f.appendErr; fail != nil {
		if err := fail(row); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rows[row.RepoID] == nil {
		f.rows[row.RepoID] = map[int64]model.SnapshotRow{}
	}
	if _, ok := f.rows[row.RepoID][row.Seq]; ok {
		return model.ErrSeqTaken
	}
	f.rows[row.RepoID][row.Seq] = row
	return nil
}

func (f *fakeIndex) ListSnapshots(_ context.Context, repoID string, limit int, beforeSeq int64) ([]model.SnapshotRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.SnapshotRow
	for s, r := range f.rows[repoID] {
		if beforeSeq > 0 && s >= beforeSeq {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq > out[j].Seq })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeIndex) row(repoID string, seq int64) (model.SnapshotRow, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[repoID][seq]
	return r, ok
}

func (f *fakeIndex) RecordChanges(_ context.Context, repoID string, seq int64, changes []model.SnapshotChange) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return f.recordErr
	}
	if f.changes == nil {
		f.changes = map[string]map[int64][]model.SnapshotChange{}
	}
	if f.changes[repoID] == nil {
		f.changes[repoID] = map[int64][]model.SnapshotChange{}
	}
	f.changes[repoID][seq] = changes
	return nil
}

func (f *fakeIndex) UnindexedSeqs(_ context.Context, repoID string) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int64
	for seq := range f.rows[repoID] {
		if _, ok := f.changes[repoID][seq]; !ok {
			out = append(out, seq)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (f *fakeIndex) FileVersions(_ context.Context, repoID, path string, limit int, beforeSeq int64) ([]model.FileVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.FileVersion
	for seq, changes := range f.changes[repoID] {
		if beforeSeq > 0 && seq >= beforeSeq {
			continue
		}
		for _, c := range changes {
			if c.Path == path {
				r := f.rows[repoID][seq]
				out = append(out, model.FileVersion{Seq: seq, Kind: c.Kind, AuthorUserID: r.AuthorUserID, Message: r.Message, CreatedAt: r.CreatedAt})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq > out[j].Seq })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeIndex) forgetChanges() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changes = nil
}

// failingStore wraps a RenderStore, counting writes and optionally failing
// writes whose key starts with failPrefix.
type failingStore struct {
	inner      renderstore.RenderStore
	mu         sync.Mutex
	failPrefix string
	writes     int
}

func (f *failingStore) Write(repoID, key string, data []byte) error {
	f.mu.Lock()
	fail := f.failPrefix != "" && strings.HasPrefix(key, f.failPrefix)
	if !fail {
		f.writes++
	}
	f.mu.Unlock()
	if fail {
		return errors.New("injected write failure")
	}
	return f.inner.Write(repoID, key, data)
}

func (f *failingStore) Read(repoID, key string) ([]byte, error) { return f.inner.Read(repoID, key) }
func (f *failingStore) Delete(repoID, key string) error         { return f.inner.Delete(repoID, key) }

func (f *failingStore) setFail(prefix string) {
	f.mu.Lock()
	f.failPrefix = prefix
	f.mu.Unlock()
}

func (f *failingStore) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

type testEnv struct {
	s     *Store
	idx   *fakeIndex
	fs    *failingStore
	inner renderstore.RenderStore
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	inner := renderstore.NewLocal(t.TempDir())
	enc, err := renderstore.NewEncryptingStore(inner, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	fs := &failingStore{inner: enc}
	idx := newFakeIndex()
	return &testEnv{s: New(fs, idx), idx: idx, fs: fs, inner: inner}
}

var ctx = context.Background()

// newOtherProcess returns a Store that does not share the in-process commit
// locks, simulating a writer in another process.
func newOtherProcess(blobs renderstore.RenderStore, idx SnapshotIndex) *Store {
	s := New(blobs, idx)
	s.locks = newLockSet()
	return s
}

func mustCommit(t *testing.T, s *Store, changes []Change) int64 {
	t.Helper()
	seq, err := s.Commit(ctx, "r1", changes, "u1", "msg", true)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	return seq
}

func readString(t *testing.T, s *Store, seq int64, path string) string {
	t.Helper()
	b, _, err := s.ReadFile(ctx, "r1", seq, path)
	if err != nil {
		t.Fatalf("ReadFile(%d, %s): %v", seq, path, err)
	}
	return string(b)
}

func TestCommit_createsLinearSnapshots(t *testing.T) {
	e := newEnv(t)
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	seq1, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("one")}}, "u1", "first", true,
		WithTime(at), WithAuthorName("Alice"))
	if err != nil || seq1 != 1 {
		t.Fatalf("seq1 = %d, %v", seq1, err)
	}
	v1 := GitBlobSHA([]byte("one"))
	seq2 := mustCommit(t, e.s, []Change{
		{Path: "a.md", Content: []byte("two"), BaseVer: v1},
		{Path: "b.md", Content: []byte("bee")},
	})
	if seq2 != 2 {
		t.Fatalf("seq2 = %d", seq2)
	}

	m1, err := e.s.Manifest(ctx, "r1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if m1.Seq != 1 || m1.Parent != 0 || m1.Author != "Alice" || m1.Message != "first" || !m1.CreatedAt.Equal(at) {
		t.Fatalf("m1 = %+v", m1)
	}
	if f, ok := m1.Find("a.md"); !ok || f.Ver != v1 || f.Size != 3 {
		t.Fatalf("m1 a.md = %+v %v", f, ok)
	}
	row1, ok := e.idx.row("r1", 1)
	if !ok || row1.AuthorUserID != "u1" || row1.ParentSeq != 0 || row1.FileCount != 1 || !row1.CreatedAt.Equal(at) {
		t.Fatalf("row1 = %+v %v", row1, ok)
	}

	head, err := e.s.Head(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if head.Seq != 2 || head.Parent != 1 || len(head.Files) != 2 {
		t.Fatalf("head = %+v", head)
	}
	if f, _ := head.Find("a.md"); f.Ver != GitBlobSHA([]byte("two")) {
		t.Fatalf("head a.md ver = %s", f.Ver)
	}
	if f, _ := head.Find("b.md"); f.Ver != GitBlobSHA([]byte("bee")) {
		t.Fatalf("head b.md ver = %s", f.Ver)
	}
	if row2, _ := e.idx.row("r1", 2); row2.ParentSeq != 1 || row2.FileCount != 2 {
		t.Fatalf("row2 = %+v", row2)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "two" {
		t.Fatalf("head a.md = %q", got)
	}
	if got := readString(t, e.s, 1, "a.md"); got != "one" {
		t.Fatalf("seq1 a.md = %q", got)
	}
	if _, _, err := e.s.ReadFile(ctx, "r1", 1, "b.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b.md at seq 1: %v", err)
	}
	if _, err := e.s.Manifest(ctx, "r1", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("manifest 3: %v", err)
	}
}

func TestHead_emptyRepo(t *testing.T) {
	e := newEnv(t)
	h, err := e.s.Head(ctx, "r1")
	if err != nil || h.Seq != 0 || h.Files == nil || len(h.Files) != 0 {
		t.Fatalf("head = %+v, %v", h, err)
	}
	if _, _, err := e.s.ReadFile(ctx, "r1", 0, "a.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadFile on empty repo: %v", err)
	}
}

func TestCommit_noEffectiveChangeCreatesNoSnapshot(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}})
	v1 := GitBlobSHA([]byte("one"))
	writes := e.fs.writeCount()
	seq := mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one"), BaseVer: v1}})
	if seq != 1 {
		t.Fatalf("seq = %d, want existing head 1", seq)
	}
	if _, ok := e.idx.row("r1", 2); ok {
		t.Fatal("no-op commit created a snapshot row")
	}
	if e.fs.writeCount() != writes {
		t.Fatal("no-op commit wrote to the store")
	}
	// Deleting an absent path and an empty change list are also no-ops.
	if seq := mustCommit(t, e.s, []Change{{Path: "zzz.md", Delete: true}}); seq != 1 {
		t.Fatalf("delete-absent seq = %d", seq)
	}
	if seq := mustCommit(t, e.s, nil); seq != 1 {
		t.Fatalf("empty commit seq = %d", seq)
	}
}

func TestCommit_staleBaseVerConflicts(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}, {Path: "b.md", Content: []byte("b")}})
	v1 := GitBlobSHA([]byte("one"))
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("two"), BaseVer: v1}})
	writes := e.fs.writeCount()

	_, err := e.s.Commit(ctx, "r1", []Change{
		{Path: "a.md", Content: []byte("three"), BaseVer: v1}, // stale
		{Path: "c.md", Content: []byte("new file")},           // fine on its own
	}, "u1", "msg", true)
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want ConflictError", err)
	}
	if !reflect.DeepEqual(ce.Paths, []string{"a.md"}) {
		t.Fatalf("paths = %v", ce.Paths)
	}
	if e.fs.writeCount() != writes {
		t.Fatal("conflicting commit wrote blobs or manifests")
	}
	if h, _ := e.idx.SnapshotHead(ctx, "r1"); h != 2 {
		t.Fatalf("head = %d", h)
	}
	// creating a path that already exists with BaseVer "" is also a conflict
	_, err = e.s.Commit(ctx, "r1", []Change{{Path: "b.md", Content: []byte("other")}}, "u1", "m", true)
	if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Paths, []string{"b.md"}) {
		t.Fatalf("create-over-existing err = %v", err)
	}
}

func TestCommit_deleteVsModifyConflicts(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}})
	v1 := GitBlobSHA([]byte("one"))
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("two"), BaseVer: v1}})

	_, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Delete: true, BaseVer: v1}}, "u1", "del", true)
	var ce *ConflictError
	if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Paths, []string{"a.md"}) {
		t.Fatalf("delete of modified file: %v", err)
	}
	// modify of a deleted file is a conflict too
	v2 := GitBlobSHA([]byte("two"))
	mustCommit(t, e.s, []Change{{Path: "a.md", Delete: true, BaseVer: v2}})
	_, err = e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("x"), BaseVer: v2}}, "u1", "mod", true)
	if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Paths, []string{"a.md"}) {
		t.Fatalf("modify of deleted file: %v", err)
	}
	h, _ := e.s.Head(ctx, "r1")
	if _, ok := h.Find("a.md"); ok || h.Seq != 3 {
		t.Fatalf("head = %+v", h)
	}
}

func TestCommit_identicalCreateIsNoop(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("same")}})
	// second writer also creates a.md (BaseVer "") with identical content
	seq, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("same")}}, "u2", "msg", true)
	if err != nil || seq != 1 {
		t.Fatalf("identical create = %d, %v", seq, err)
	}
	// identical create alongside a real change: no conflict, one snapshot
	seq, err = e.s.Commit(ctx, "r1", []Change{
		{Path: "a.md", Content: []byte("same")},
		{Path: "b.md", Content: []byte("b")},
	}, "u2", "msg", true)
	if err != nil || seq != 2 {
		t.Fatalf("mixed = %d, %v", seq, err)
	}
}

func TestCommit_differentPathsBothSucceed(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "seed.md", Content: []byte("s")}})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, p := range []string{"a.md", "b.md"} {
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			_, errs[i] = e.s.Commit(ctx, "r1", []Change{{Path: p, Content: []byte(p)}}, "u", "m", true)
		}(i, p)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	h, err := e.s.Head(ctx, "r1")
	if err != nil || h.Seq != 3 || len(h.Files) != 3 {
		t.Fatalf("head = %+v, %v", h, err)
	}
	for _, p := range []string{"seed.md", "a.md", "b.md"} {
		if _, ok := h.Find(p); !ok {
			t.Fatalf("head missing %s", p)
		}
	}
}

func TestCommit_samePathRaceExactlyOneWins(t *testing.T) {
	for round := 0; round < 20; round++ {
		e := newEnv(t)
		mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("base")}})
		base := GitBlobSHA([]byte("base"))
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = e.s.Commit(ctx, "r1", []Change{
					{Path: "a.md", Content: []byte{byte('x' + i)}, BaseVer: base},
				}, "u", "m", true)
			}(i)
		}
		close(start)
		wg.Wait()
		var nils, conflicts int
		var ce *ConflictError
		for _, err := range errs {
			switch {
			case err == nil:
				nils++
			case errors.As(err, &ce):
				conflicts++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if nils != 1 || conflicts != 1 {
			t.Fatalf("round %d: nils=%d conflicts=%d", round, nils, conflicts)
		}
		h, _ := e.s.Head(ctx, "r1")
		f, _ := h.Find("a.md")
		got := readString(t, e.s, 0, "a.md")
		if h.Seq != 2 || f.Ver != GitBlobSHA([]byte(got)) {
			t.Fatalf("round %d: head %+v content %q", round, h, got)
		}
	}
}

// A writer in another process (a second Store sharing blobs and index) wins
// the seq while we are between writing our manifest and appending the row.
// We must retry against the fresh head, re-checking only our paths.
func TestCommit_retriesOnSeqTaken(t *testing.T) {
	e := newEnv(t)
	other := newOtherProcess(e.fs, e.idx)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("a")}, {Path: "b.md", Content: []byte("b")}})
	var once sync.Once
	e.idx.beforeAppend = func(row model.SnapshotRow) {
		if row.AuthorUserID != "me" {
			return
		}
		once.Do(func() {
			if _, err := other.Commit(ctx, "r1", []Change{
				{Path: "b.md", Content: []byte("b2"), BaseVer: GitBlobSHA([]byte("b"))},
			}, "them", "theirs", true); err != nil {
				t.Errorf("competing commit: %v", err)
			}
		})
	}
	seq, err := e.s.Commit(ctx, "r1", []Change{
		{Path: "a.md", Content: []byte("a2"), BaseVer: GitBlobSHA([]byte("a"))},
	}, "me", "mine", true)
	if err != nil || seq != 3 {
		t.Fatalf("seq = %d, %v", seq, err)
	}
	m2, _ := e.s.Manifest(ctx, "r1", 2)
	if m2.Message != "theirs" {
		t.Fatalf("seq 2 manifest = %+v", m2)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "a2" {
		t.Fatalf("a.md = %q", got)
	}
	if got := readString(t, e.s, 0, "b.md"); got != "b2" {
		t.Fatalf("b.md = %q", got)
	}
	if r, _ := e.idx.row("r1", 3); r.ParentSeq != 2 || r.AuthorUserID != "me" {
		t.Fatalf("row 3 = %+v", r)
	}
}

// Another writer commits the same seq (manifest and row) after we read the
// head but before we write our manifest: we must not overwrite its
// committed manifest, and must retry on top of it.
func TestCommit_neverOverwritesCommittedManifest(t *testing.T) {
	e := newEnv(t)
	other := newOtherProcess(e.fs, e.idx)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("a")}, {Path: "b.md", Content: []byte("b")}})
	var fired atomic.Bool
	e.idx.afterHead = func() {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		if _, err := other.Commit(ctx, "r1", []Change{
			{Path: "b.md", Content: []byte("b2"), BaseVer: GitBlobSHA([]byte("b"))},
		}, "them", "theirs", true); err != nil {
			t.Errorf("competing commit: %v", err)
		}
	}
	seq, err := e.s.Commit(ctx, "r1", []Change{
		{Path: "a.md", Content: []byte("a2"), BaseVer: GitBlobSHA([]byte("a"))},
	}, "me", "mine", true)
	e.idx.afterHead = nil
	if err != nil || seq != 3 {
		t.Fatalf("seq = %d, %v", seq, err)
	}
	m2, err := e.s.Manifest(ctx, "r1", 2)
	if err != nil || m2.Message != "theirs" {
		t.Fatalf("committed seq 2 manifest overwritten: %+v %v", m2, err)
	}
	if got := readString(t, e.s, 2, "b.md"); got != "b2" {
		t.Fatalf("seq 2 b.md = %q", got)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "a2" {
		t.Fatalf("a.md = %q", got)
	}
	if got := readString(t, e.s, 0, "b.md"); got != "b2" {
		t.Fatalf("b.md = %q", got)
	}
}

func TestCommit_retryDetectsConflictOnSamePath(t *testing.T) {
	e := newEnv(t)
	other := newOtherProcess(e.fs, e.idx)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("a")}})
	base := GitBlobSHA([]byte("a"))
	var once sync.Once
	e.idx.beforeAppend = func(row model.SnapshotRow) {
		if row.AuthorUserID != "me" {
			return
		}
		once.Do(func() {
			if _, err := other.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("theirs"), BaseVer: base}}, "them", "t", true); err != nil {
				t.Errorf("competing commit: %v", err)
			}
		})
	}
	_, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("mine"), BaseVer: base}}, "me", "m", true)
	var ce *ConflictError
	if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Paths, []string{"a.md"}) {
		t.Fatalf("err = %v", err)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "theirs" {
		t.Fatalf("a.md = %q", got)
	}
	if h, _ := e.idx.SnapshotHead(ctx, "r1"); h != 2 {
		t.Fatalf("head = %d", h)
	}
}

func TestCommit_crashBeforeHeadLeavesHeadIntact(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}})
	e.fs.setFail("snapshots/")
	_, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("two"), BaseVer: GitBlobSHA([]byte("one"))}}, "u1", "m", true)
	if err == nil {
		t.Fatal("commit should fail when the manifest write fails")
	}
	if h, _ := e.idx.SnapshotHead(ctx, "r1"); h != 1 {
		t.Fatalf("index head = %d", h)
	}
	h, err := e.s.Head(ctx, "r1")
	if err != nil || h.Seq != 1 {
		t.Fatalf("head = %+v, %v", h, err)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "one" {
		t.Fatalf("a.md = %q", got)
	}
	// recovery: once the store works again the next commit takes seq 2
	e.fs.setFail("")
	if seq := mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("two"), BaseVer: GitBlobSHA([]byte("one"))}}); seq != 2 {
		t.Fatalf("seq = %d", seq)
	}
}

// failingIndex fails every AppendSnapshot with a non-CAS error, leaving the
// manifest written but unindexed (an orphan).
type failingIndex struct{ *fakeIndex }

func (failingIndex) AppendSnapshot(context.Context, model.SnapshotRow) error {
	return errors.New("db down")
}

func TestCommit_orphanManifestIsNotServedAndIsReplaced(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}})
	broken := New(e.fs, failingIndex{e.idx})
	if _, err := broken.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("orphan"), BaseVer: GitBlobSHA([]byte("one"))}}, "u", "o", true); err == nil {
		t.Fatal("commit should fail when the index append fails")
	}
	if _, err := e.s.Manifest(ctx, "r1", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphan manifest served: %v", err)
	}
	seq := mustCommit(t, e.s, []Change{{Path: "b.md", Content: []byte("b")}})
	if seq != 2 {
		t.Fatalf("seq = %d", seq)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "one" {
		t.Fatalf("a.md = %q (orphan leaked into head)", got)
	}
	if got := readString(t, e.s, 0, "b.md"); got != "b" {
		t.Fatalf("b.md = %q", got)
	}
}

func TestPutManifest_neverOverwritesDifferentSnapshot(t *testing.T) {
	b, _ := newTestIO(t)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := &Manifest{Seq: 1, Message: "first", CreatedAt: at}
	if err := b.putManifest("r1", m); err != nil {
		t.Fatal(err)
	}
	// identical retry is accepted
	if err := b.putManifest("r1", &Manifest{Seq: 1, Message: "first", CreatedAt: at}); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	err := b.putManifest("r1", &Manifest{Seq: 1, Message: "other", CreatedAt: at})
	if !errors.Is(err, errManifestExists) {
		t.Fatalf("overwrite err = %v", err)
	}
	got, _ := b.getManifest("r1", 1)
	if got.Message != "first" {
		t.Fatalf("manifest overwritten: %+v", got)
	}
}

func TestPutManifest_doesNotMutateCallerAndMarshalsEmptyFiles(t *testing.T) {
	b, inner := newTestIO(t)
	files := []FileRef{{Path: "b.md"}, {Path: "a.md"}}
	if err := b.putManifest("r1", &Manifest{Seq: 1, Files: files}); err != nil {
		t.Fatal(err)
	}
	if files[0].Path != "b.md" {
		t.Fatal("putManifest sorted the caller's slice")
	}
	if err := b.putManifest("r1", &Manifest{Seq: 2}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := inner.Read("r1", "snapshots/2.json"); raw == nil {
		t.Fatal("manifest 2 missing")
	}
	data, err := b.rs.Read("r1", "snapshots/2.json")
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(data, &generic); err != nil {
		t.Fatal(err)
	}
	if string(generic["files"]) != "[]" {
		t.Fatalf("files marshalled as %s", generic["files"])
	}
	got, _ := b.getManifest("r1", 2)
	if got.Files == nil {
		t.Fatal("getManifest returned nil Files")
	}
}

// corruptOnce returns a read error for the first read of key.
type corruptOnce struct {
	renderstore.RenderStore
	key  string
	done atomic.Bool
}

func (c *corruptOnce) Read(repoID, key string) ([]byte, error) {
	if key == c.key && c.done.CompareAndSwap(false, true) {
		return nil, errors.New("cipher: message authentication failed")
	}
	return c.RenderStore.Read(repoID, key)
}

func TestPutBlob_rewritesUnreadableExistingBlob(t *testing.T) {
	b, _ := newTestIO(t)
	content := []byte("body")
	h, err := b.putBlob("r1", content)
	if err != nil {
		t.Fatal(err)
	}
	cb := &blobIO{rs: &corruptOnce{RenderStore: b.rs, key: "blobs/" + h}}
	if _, err := cb.putBlob("r1", content); err != nil {
		t.Fatalf("putBlob over unreadable blob: %v", err)
	}
	got, err := cb.getBlob("r1", h)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("getBlob = %q, %v", got, err)
	}
}

func TestCommit_checkBaseVerFalseSkipsCheck(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}, {Path: "b.md", Content: []byte("b")}})
	seq, err := e.s.Commit(ctx, "r1", []Change{
		{Path: "a.md", Content: []byte("old plugin write")}, // no BaseVer
		{Path: "b.md", Delete: true, BaseVer: "stale"},
	}, "u1", "m", false)
	if err != nil || seq != 2 {
		t.Fatalf("seq = %d, %v", seq, err)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "old plugin write" {
		t.Fatalf("a.md = %q", got)
	}
	h, _ := e.s.Head(ctx, "r1")
	if _, ok := h.Find("b.md"); ok {
		t.Fatal("b.md not deleted")
	}
}

func TestCommit_rejectsInvalidChanges(t *testing.T) {
	e := newEnv(t)
	for _, cs := range [][]Change{
		{{Path: "", Content: []byte("x")}},
		{{Path: "a.md", Content: []byte("x")}, {Path: "a.md", Content: []byte("y")}},
	} {
		if _, err := e.s.Commit(ctx, "r1", cs, "u", "m", true); err == nil {
			t.Errorf("accepted %+v", cs)
		}
	}
}

func TestRestore_wholeRepoWritesNewSnapshot(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}, {Path: "b.md", Content: []byte("b")}})
	mustCommit(t, e.s, []Change{
		{Path: "a.md", Content: []byte("two"), BaseVer: GitBlobSHA([]byte("one"))},
		{Path: "b.md", Delete: true, BaseVer: GitBlobSHA([]byte("b"))},
		{Path: "c.md", Content: []byte("c")},
	})
	seq, err := e.s.Restore(ctx, "r1", 1, "", "u9")
	if err != nil || seq != 3 {
		t.Fatalf("restore = %d, %v", seq, err)
	}
	h, _ := e.s.Head(ctx, "r1")
	if h.Seq != 3 || h.Parent != 2 || len(h.Files) != 2 {
		t.Fatalf("head = %+v", h)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "one" {
		t.Fatalf("a.md = %q", got)
	}
	if got := readString(t, e.s, 0, "b.md"); got != "b" {
		t.Fatalf("b.md = %q", got)
	}
	if _, ok := h.Find("c.md"); ok {
		t.Fatal("c.md survived whole-repo restore")
	}
	if r, _ := e.idx.row("r1", 3); r.AuthorUserID != "u9" {
		t.Fatalf("row = %+v", r)
	}
	// history is preserved
	if got := readString(t, e.s, 2, "a.md"); got != "two" {
		t.Fatalf("seq 2 a.md = %q", got)
	}
	// restoring the current head still writes a new snapshot
	if seq, err := e.s.Restore(ctx, "r1", 3, "", "u9"); err != nil || seq != 4 {
		t.Fatalf("restore of head = %d, %v", seq, err)
	}
}

func TestRestore_singlePath(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}, {Path: "b.md", Content: []byte("b")}})
	mustCommit(t, e.s, []Change{
		{Path: "a.md", Content: []byte("two"), BaseVer: GitBlobSHA([]byte("one"))},
		{Path: "b.md", Content: []byte("b2"), BaseVer: GitBlobSHA([]byte("b"))},
	})
	seq, err := e.s.Restore(ctx, "r1", 1, "a.md", "u9")
	if err != nil || seq != 3 {
		t.Fatalf("restore = %d, %v", seq, err)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "one" {
		t.Fatalf("a.md = %q", got)
	}
	if got := readString(t, e.s, 0, "b.md"); got != "b2" {
		t.Fatalf("b.md = %q (single-path restore touched other files)", got)
	}
	if _, err := e.s.Restore(ctx, "r1", 1, "missing.md", "u9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing path: %v", err)
	}
	if _, err := e.s.Restore(ctx, "r1", 99, "", "u9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing seq: %v", err)
	}
}

func TestDeleteRepo_removesBlobsAndManifests(t *testing.T) {
	e := newEnv(t)
	// more snapshots than one ListSnapshots page
	var prev string
	for i := 0; i < listPageSize+5; i++ {
		content := []byte{byte(i), byte(i >> 8)}
		var base string
		if i > 0 {
			base = prev
		}
		mustCommit(t, e.s, []Change{{Path: "a.md", Content: content, BaseVer: base}})
		prev = GitBlobSHA(content)
	}
	mustCommit(t, e.s, []Change{{Path: "other.md", Content: []byte("o")}})
	// a different repo must be untouched
	if _, err := e.s.Commit(ctx, "r2", []Change{{Path: "a.md", Content: []byte{0, 0}}}, "u", "m", true); err != nil {
		t.Fatal(err)
	}

	if err := e.s.DeleteRepo(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	walker, ok := e.inner.(interface {
		WalkRepoEntries(repoID string, fn func(notePath string) error) error
	})
	if !ok {
		t.Fatal("local store does not support WalkRepoEntries")
	}
	var left []string
	if err := walker.WalkRepoEntries("r1", func(p string) error { left = append(left, p); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	if got, _, err := e.s.ReadFile(ctx, "r2", 0, "a.md"); err != nil || !bytes.Equal(got, []byte{0, 0}) {
		t.Fatalf("r2 damaged: %q %v", got, err)
	}
	// idempotent
	if err := e.s.DeleteRepo(ctx, "r1"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}

// Writer A is parked after writing its blob and manifest, before the index
// append. Writer B, on a different Store instance over the same repo, must
// not write anything until A is released: the commit lock is shared.
func TestCommit_lockSharedAcrossStoreInstances(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("base")}})
	base := GitBlobSHA([]byte("base"))

	parked := make(chan struct{})
	release := make(chan struct{})
	e.idx.beforeAppend = func(row model.SnapshotRow) {
		if row.AuthorUserID != "A" {
			return
		}
		close(parked)
		<-release
	}

	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errA = e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("from-A"), BaseVer: base}}, "A", "a", true)
	}()
	<-parked
	writesAtPark := e.fs.writeCount()

	other := New(e.fs, e.idx) // distinct instance, shares the global lock
	bDone := make(chan struct{})
	go func() {
		defer close(bDone)
		_, errB = other.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("from-B"), BaseVer: base}}, "B", "b", true)
	}()
	select {
	case <-bDone:
		t.Fatal("B finished while A was parked: commit lock is not shared")
	case <-time.After(200 * time.Millisecond):
	}
	if n := e.fs.writeCount(); n != writesAtPark {
		t.Fatalf("B wrote %d object(s) while A held the commit lock", n-writesAtPark)
	}

	close(release)
	wg.Wait()
	<-bDone
	var ce *ConflictError
	if errA != nil || !errors.As(errB, &ce) {
		t.Fatalf("errA = %v, errB = %v", errA, errB)
	}
	m, err := e.s.Manifest(ctx, "r1", 2)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := m.Find("a.md")
	if f.Ver != GitBlobSHA([]byte("from-A")) || m.Author != "A" {
		t.Fatalf("manifest 2 = %+v", m)
	}
	if got := readString(t, e.s, 0, "a.md"); got != "from-A" {
		t.Fatalf("a.md = %q", got)
	}
}

func TestCommit_errContentionAfterRepeatedLostRaces(t *testing.T) {
	e := newEnv(t)
	other := newOtherProcess(e.fs, e.idx)
	n := 0
	e.idx.beforeAppend = func(row model.SnapshotRow) {
		if row.AuthorUserID != "me" {
			return
		}
		n++
		if _, err := other.Commit(ctx, "r1", []Change{{Path: "o.md", Content: []byte{byte(n)}}}, "them", "t", false); err != nil {
			t.Errorf("competing commit: %v", err)
		}
	}
	_, err := e.s.Commit(ctx, "r1", []Change{{Path: "a.md", Content: []byte("a")}}, "me", "mine", true)
	if !errors.Is(err, ErrContention) {
		t.Fatalf("err = %v, want ErrContention", err)
	}
}

func TestCommit_forceOverwritesChangedPathWithStaleBaseVer(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "x.css", Content: []byte("one")}})
	// empty BaseVer over an existing path: would conflict without Force
	if seq := mustCommit(t, e.s, []Change{{Path: "x.css", Content: []byte("two"), Force: true}}); seq != 2 {
		t.Fatalf("seq = %d, want 2", seq)
	}
	// stale BaseVer
	if seq := mustCommit(t, e.s, []Change{{Path: "x.css", Content: []byte("three"), BaseVer: "stale", Force: true}}); seq != 3 {
		t.Fatalf("seq = %d, want 3", seq)
	}
	if got := readString(t, e.s, 0, "x.css"); got != "three" {
		t.Fatalf("x.css = %q", got)
	}
	// forced delete with a stale BaseVer
	if seq := mustCommit(t, e.s, []Change{{Path: "x.css", Delete: true, BaseVer: "stale", Force: true}}); seq != 4 {
		t.Fatalf("delete seq = %d, want 4", seq)
	}
}

func TestCommit_forceIdenticalContentIsNoop(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "x.css", Content: []byte("one")}})
	writes := e.fs.writeCount()
	if seq := mustCommit(t, e.s, []Change{{Path: "x.css", Content: []byte("one"), Force: true}}); seq != 1 {
		t.Fatalf("seq = %d, want existing head 1", seq)
	}
	if _, ok := e.idx.row("r1", 2); ok {
		t.Fatal("forced identical write created a snapshot")
	}
	if e.fs.writeCount() != writes {
		t.Fatal("forced identical write wrote to the store")
	}
}

func TestCommit_forceDoesNotExemptSiblings(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("a")}, {Path: "x.css", Content: []byte("one")}})
	writes := e.fs.writeCount()
	_, err := e.s.Commit(ctx, "r1", []Change{
		{Path: "x.css", Content: []byte("two"), Force: true},
		{Path: "a.md", Content: []byte("a2"), BaseVer: "stale"},
	}, "u1", "msg", true)
	var ce *ConflictError
	if !errors.As(err, &ce) || !reflect.DeepEqual(ce.Paths, []string{"a.md"}) {
		t.Fatalf("err = %v, want conflict on a.md only", err)
	}
	if e.fs.writeCount() != writes {
		t.Fatal("conflicting commit wrote blobs or manifests")
	}
	if got := readString(t, e.s, 0, "x.css"); got != "one" {
		t.Fatalf("x.css = %q, forced sibling must not be written", got)
	}
}

// Force is re-applied on every CAS attempt: a forced change still wins after
// losing the seq race to a writer that changed the same path.
func TestCommit_forceHonouredOnRetry(t *testing.T) {
	e := newEnv(t)
	other := newOtherProcess(e.fs, e.idx)
	mustCommit(t, e.s, []Change{{Path: "x.css", Content: []byte("one")}})
	base := GitBlobSHA([]byte("one"))
	var once sync.Once
	e.idx.beforeAppend = func(row model.SnapshotRow) {
		if row.AuthorUserID != "me" {
			return
		}
		once.Do(func() {
			if _, err := other.Commit(ctx, "r1", []Change{{Path: "x.css", Content: []byte("theirs"), BaseVer: base}}, "them", "t", true); err != nil {
				t.Errorf("competing commit: %v", err)
			}
		})
	}
	seq, err := e.s.Commit(ctx, "r1", []Change{{Path: "x.css", Content: []byte("mine"), BaseVer: base, Force: true}}, "me", "m", true)
	if err != nil {
		t.Fatalf("forced commit after lost race: %v", err)
	}
	if seq != 3 {
		t.Fatalf("seq = %d, want 3", seq)
	}
	if got := readString(t, e.s, 0, "x.css"); got != "mine" {
		t.Fatalf("x.css = %q", got)
	}
}

// An empty file is a legitimate repo file (e.g. .gitkeep). The encrypting
// store hands empty plaintext back as nil, which must not read as "missing".
func TestCommit_emptyFileRoundTrips(t *testing.T) {
	e := newEnv(t)
	seq := mustCommit(t, e.s, []Change{{Path: ".gitkeep", Content: []byte{}}, {Path: "a.md", Content: []byte("a")}})
	b, ref, err := e.s.ReadFile(ctx, "r1", seq, ".gitkeep")
	if err != nil {
		t.Fatalf("ReadFile empty file: %v", err)
	}
	if b == nil || len(b) != 0 || ref.Size != 0 || ref.Ver != GitBlobSHA(nil) {
		t.Fatalf("got %q (nil=%v), ref %+v", b, b == nil, ref)
	}
	var buf bytes.Buffer
	if err := e.s.Export(ctx, "r1", 0, &buf); err != nil {
		t.Fatalf("Export with empty file: %v", err)
	}
}
