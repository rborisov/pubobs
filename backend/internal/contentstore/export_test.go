package contentstore

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"testing"
)

func zipEntries(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		d, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(d)
	}
	return out
}

func TestExport_headAndOlderSeq(t *testing.T) {
	e := newEnv(t)
	s1 := mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}, {Path: "d/b.csv", Content: []byte("x,y")}})
	if _, err := e.s.Commit(ctx, "r1", []Change{{Path: "c.md", Content: []byte("three")}}, "u1", "m", false); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := e.s.Export(ctx, "r1", 0, &buf); err != nil {
		t.Fatal(err)
	}
	got := zipEntries(t, buf.Bytes())
	want := map[string]string{"a.md": "one", "d/b.csv": "x,y", "c.md": "three"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q", k, got[k])
		}
	}

	buf.Reset()
	if err := e.s.Export(ctx, "r1", s1, &buf); err != nil {
		t.Fatal(err)
	}
	if got := zipEntries(t, buf.Bytes()); len(got) != 2 || got["a.md"] != "one" {
		t.Fatalf("seq1 export: %v", got)
	}
}

func TestExport_unknownSeqNotFound(t *testing.T) {
	e := newEnv(t)
	mustCommit(t, e.s, []Change{{Path: "a.md", Content: []byte("one")}})
	err := e.s.Export(ctx, "r1", 9, io.Discard)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestExport_rejectsUnsafeNames(t *testing.T) {
	for _, p := range []string{"../evil", "/abs", "a/../b", "a\\b", "", "a//b", "./a"} {
		if safeZipName(p) {
			t.Errorf("%q should be unsafe", p)
		}
	}
	for _, p := range []string{"a.md", "d/e/f.csv", "ünï.md"} {
		if !safeZipName(p) {
			t.Errorf("%q should be safe", p)
		}
	}
}

func TestCommit_rejectsInvalidPaths(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.Commit(ctx, "r1", []Change{{Path: "ok.md", Content: []byte("x")}}, "u", "m", false); err != nil {
		t.Fatal(err)
	}
	before, _ := e.s.Head(ctx, "r1")
	for _, p := range []string{"", ".", "..", "../x", "a/../../b", "/abs", "a\\b", "a\x00b", "a//b", "a/./b", "a/", "x\n/y"} {
		for _, del := range []bool{false, true} {
			_, err := e.s.Commit(ctx, "r1", []Change{
				{Path: "fine.md", Content: []byte("y")},
				{Path: p, Content: []byte("z"), Delete: del},
			}, "u", "m", false)
			if !errors.Is(err, ErrInvalidPath) {
				t.Errorf("path %q delete=%v: got %v, want ErrInvalidPath", p, del, err)
			}
		}
	}
	after, _ := e.s.Head(ctx, "r1")
	if after.Seq != before.Seq || len(after.Files) != 1 {
		t.Fatalf("head changed: %+v", after)
	}
}
