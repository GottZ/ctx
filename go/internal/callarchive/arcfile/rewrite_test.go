package arcfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// rewriteSource is a file of three tenant groups in five frames, written with a
// window of 1 MiB: a frame that is encoded anew has another header than one that
// is copied, if it is longer than a block (128 KiB); a shorter one names no window.
func rewriteSource(t *testing.T) ([]byte, *Index) {
	t.Helper()
	at := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	end := at.AddDate(0, 0, 1)
	var b bytes.Buffer
	w, err := NewWriter(&b, Header{Archive: &Archive{ID: uuid.NewString(), RangeStart: &at, RangeEnd: &end, Part: 1, Generation: 1}, CtxVersion: "old", Migration: 216}, WriterOptions{WindowBytes: 1 << 20, FrameBytes: 200_000})
	if err != nil {
		t.Fatal(err)
	}
	owners := []string{uuid.NewString(), uuid.NewString(), ""}
	for g, owner := range owners {
		for i := range []int{4, 1, 12}[g] {
			r := &Row{Columns: json.RawMessage(fmt.Sprintf(`{"id": %q, "created_at": %q, "scopes": ["s%d"], "block_ids": [%q], "zz": {"b": 1.50}, "esc": "\/\u00e4"}`, uuid.NewString(), at.Add(time.Duration(i)*time.Minute).Format(time.RFC3339Nano), g, uuid.NewString())),
				Request: fmt.Appendf(nil, "request %d of %d %s", i, g, strings.Repeat("wort ", 11_000)), Response: []byte{0xff, byte(i)}, ScopeTenants: []string{owner}, Log: &Log{}}
			if err := w.Write(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	idx, err := w.Close(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Frames) != 5 {
		t.Fatalf("frames %+v, want 5", idx.Frames)
	}
	return b.Bytes(), idx
}

// lines are the row lines of a file, in its order.
func fileLines(t *testing.T, b []byte) (lines []string, idx *Index) {
	t.Helper()
	idx, err := Read(bytes.NewReader(b), ReaderOptions{}, func(r *Row) error { lines = append(lines, string(r.Line())); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return lines, idx
}

// TestRewrite: whatever goes, each row that stays has its line and its place, a
// frame that loses no row has its bytes, and the index is that of the new file.
func TestRewrite(t *testing.T) {
	src, was := rewriteSource(t)
	before, _ := fileLines(t, src)
	for name, gone := range map[string][]int{
		"nothing": nil, "one row": {2}, "a frame of its own": {4}, "the first and the last": {0, len(before) - 1},
		"a frame whole and part of the next": {5, 6, 7, 8, 9, 10}, "all but one": seq(1, len(before)),
	} {
		t.Run(name, func(t *testing.T) {
			hit, at := make([]bool, len(was.Frames)), 0
			for i, f := range was.Frames {
				for range f.Rows {
					hit[i] = hit[i] || slices.Contains(gone, at)
					at++
				}
			}
			h := Header{Archive: &Archive{ID: was.Archive.ID, RangeStart: was.Archive.RangeStart, RangeEnd: was.Archive.RangeEnd, Part: 1, Generation: 2}, CtxVersion: "new", Migration: was.Migration}
			var out bytes.Buffer
			n := 0
			from, to, err := Rewrite(&out, bytes.NewReader(src), h, WriterOptions{}, func(f int) bool { return f < len(hit) && !hit[f] },
				func(*Row) (bool, error) { n++; return !slices.Contains(gone, n-1), nil }, func() any { return map[string]int{"rows": n - len(gone)} })
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(from, was) {
				t.Errorf("the index of the source: %+v, want %+v", from, was)
			}
			var want []string
			for i, l := range before {
				if !slices.Contains(gone, i) {
					want = append(want, l)
				}
			}
			got, idx := fileLines(t, out.Bytes())
			if !slices.Equal(got, want) {
				t.Errorf("%d lines, want %d as they were", len(got), len(want))
			}
			if !reflect.DeepEqual(to, idx) {
				t.Errorf("the index written %+v, read %+v", to, idx)
			}
			if idx.Archive.Generation != 2 || idx.CtxVersion != "new" || idx.Migration != 216 {
				t.Errorf("header %+v", idx)
			}
			next := 0
			for i, f := range was.Frames {
				if hit[i] {
					if next < len(idx.Frames) && idx.Frames[next].Rows < f.Rows && slices.Equal(idx.Frames[next].Tenants, f.Tenants) {
						next++ // what is left of it
					}
					continue
				}
				g := idx.Frames[next]
				next++
				if !bytes.Equal(out.Bytes()[g.Offset:g.Offset+g.Bytes], src[f.Offset:f.Offset+f.Bytes]) || g.Rows != f.Rows || g.PlainBytes != f.PlainBytes || !slices.Equal(g.Tenants, f.Tenants) {
					t.Errorf("frame %d was not copied: %+v, was %+v", i, g, f)
				}
			}
		})
	}
}

// TestRewriteWithASmallerWindow: a copied frame keeps the limits that the header
// of the new file gives.
func TestRewriteWithASmallerWindow(t *testing.T) {
	src, was := rewriteSource(t)
	var out bytes.Buffer
	if _, _, err := Rewrite(&out, bytes.NewReader(src), Header{Archive: was.Archive}, WriterOptions{WindowBytes: 128 << 10}, func(f int) bool { return f < len(was.Frames) },
		func(*Row) (bool, error) { return true, nil }, func() any { return nil }); err != nil {
		t.Fatal(err)
	}
	want, _ := fileLines(t, src)
	if got, _ := fileLines(t, out.Bytes()); !slices.Equal(got, want) {
		t.Errorf("%d lines, want %d as they were", len(got), len(want))
	}
}

func seq(from, to int) (s []int) {
	for ; from < to; from++ {
		s = append(s, from)
	}
	return s
}

type failAfter struct{ n int }

var errTarget = errors.New("the target is full")

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n -= len(p); f.n < 0 {
		return 0, errTarget
	}
	return len(p), nil
}

// TestRewriteFails: what is wrong with the source, the target or the plan ends
// the rewrite, and says which it was.
func TestRewriteFails(t *testing.T) {
	src, was := rewriteSource(t)
	h := Header{Archive: was.Archive}
	all := func(f int) bool { return f < len(was.Frames) }
	none := func(int) bool { return false }
	stay := func(*Row) (bool, error) { return true, nil }
	counts := func() any { return nil }
	run := func(dst *failAfter, b []byte, whole func(int) bool, keep func(*Row) (bool, error)) error {
		_, _, err := Rewrite(dst, bytes.NewReader(b), h, WriterOptions{WindowBytes: 1 << 20}, whole, keep, counts)
		return err
	}
	big := func() *failAfter { return &failAfter{1 << 20} }
	if err := run(big(), src, all, stay); err != nil {
		t.Fatalf("the source as it is: %v", err)
	}
	for _, whole := range []func(int) bool{all, none} {
		for _, n := range []int{1, int(was.Frames[0].Offset) + 10, int(was.Frames[3].Offset) + 10, len(src) - 20} {
			if err := run(&failAfter{n}, src, whole, stay); !errors.Is(err, errTarget) || errors.Is(err, ErrDamaged) {
				t.Errorf("a target that fails after %d bytes: %v", n, err)
			}
		}
		bad := bytes.Clone(src)
		bad[len(bad)/2] ^= 1
		if err := run(big(), bad, whole, stay); !errors.Is(err, ErrDamaged) {
			t.Errorf("a damaged source: %v", err)
		}
		if err := run(big(), src[:len(src)-1], whole, stay); !errors.Is(err, ErrDamaged) {
			t.Errorf("a cut source: %v", err)
		}
	}
	if err := run(big(), src, all, func(*Row) (bool, error) { return false, nil }); !errors.Is(err, ErrFrames) {
		t.Errorf("a row of a copied frame is to go: %v", err)
	}
	if err := run(big(), src, none, func(*Row) (bool, error) { return false, nil }); err == nil || !strings.Contains(err.Error(), "no row is left") {
		t.Errorf("every row is to go: %v", err)
	}
	stop := errors.New("stop")
	if err := run(big(), src, none, func(*Row) (bool, error) { return false, stop }); !errors.Is(err, stop) {
		t.Errorf("an error of keep: %v", err)
	}
	h.Archive = nil // a version 1 file has none
	v1, err := os.ReadFile("testdata/v1-export.zst")
	if err != nil {
		t.Fatal(err)
	}
	for _, whole := range []func(int) bool{all, none} {
		if err := run(big(), v1, whole, stay); !errors.Is(err, ErrFormat) {
			t.Errorf("a version 1 file: %v", err)
		}
	}
}
