package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/testtree"
)

// TestRunExitWithoutDB pins the exit code contract on every path that needs
// no database: usage, flags and the perimeter end the run with 1 before the
// boot, and a refused target leaves no file behind.
func TestRunExitWithoutDB(t *testing.T) {
	d := testtree.Scratch(t)
	if err := os.Mkdir(filepath.Join(d, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.MkdirTemp("/tmp", "callarchive-perimeter-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		args   []string
		stderr string // a part the message must carry
		file   string // a target that must not exist afterwards
	}{
		{"no command", nil, "usage", ""},
		{"unknown command", []string{"dump"}, "unknown command", ""},
		{"export without -out", []string{"export"}, "-out is required", ""},
		{"export under /tmp", []string{"export", "-out", filepath.Join(tmp, "x.ctxarc")}, "perimeter", filepath.Join(tmp, "x.ctxarc")},
		{"export in a git tree", []string{"export", "-out", filepath.Join(d, "x.ctxarc")}, "git working tree", filepath.Join(d, "x.ctxarc")},
		{"export without the suffix", []string{"export", "-out", filepath.Join(d, "x.jsonl"), "-into-git-tree"}, ".ctxarc", filepath.Join(d, "x.jsonl")},
		{"export with a bad call id", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-call", "nope"}, "-call", ""},
		{"export with a bad -since", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-since", "yesterday"}, "-since", ""},
		{"export with extra arguments", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "more"}, "unexpected", ""},
		{"export with a -scope that names none", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-into-git-tree", "-scope", ","}, `-scope: "," names no entry`, filepath.Join(d, "y.ctxarc")},
		{"export with a -pipeline that names none", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-into-git-tree", "-pipeline", " , "}, `-pipeline: " , " names no entry`, filepath.Join(d, "y.ctxarc")},
		{"show with a blank -scope", []string{"show", "-scope", " "}, `-scope: " " names no entry`, ""},
		{"export with a window that is no power of two", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-into-git-tree", "-window-mib", "100"}, "-window-mib", filepath.Join(d, "y.ctxarc")},
		{"export with a window past the format's", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-into-git-tree", "-window-mib", "256"}, "-window-mib", filepath.Join(d, "y.ctxarc")},
		{"export with an empty frame", []string{"export", "-out", filepath.Join(d, "y.ctxarc"), "-into-git-tree", "-frame-mib", "0"}, "-frame-mib", filepath.Join(d, "y.ctxarc")},
		{"verify without a file", []string{"verify"}, "which file", ""},
		{"verify with two files", []string{"verify", "a", "b"}, "unexpected arguments: b", ""},
		{"verify of a file that is not there", []string{"verify", filepath.Join(d, "none.ctxarc")}, "no such file", ""},
		{"verify without memory", []string{"verify", "-memory-mib", "0", "a"}, "-memory-mib", ""},
		{"index with a file name of an archive", []string{"index", "a", "-out", filepath.Join(d, "x.ctxarc"), "-into-git-tree"}, "must end in .ctxidx", filepath.Join(d, "x.ctxarc")},
		{"index in a git tree", []string{"index", "a", "-out", filepath.Join(d, "x.ctxidx")}, "git working tree", filepath.Join(d, "x.ctxidx")},
		{"show of a file that is not there", []string{"show", "-file", filepath.Join(d, "none.ctxarc")}, "no such file", ""},
		{"show with an empty -file", []string{"show", "-file", ""}, "-file: names no file", ""},
		{"show with an unknown flag", []string{"show", "-bogus"}, "bogus", ""},
		{"show with a negative limit", []string{"show", "-limit", "-1"}, "-limit", ""},
		{"show with -content-max 0", []string{"show", "-content", "-content-max", "0"}, "-content-max", ""},
		{"show with a bad -until", []string{"show", "-until", "2026-13-01"}, "-until", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(c.args, &stdout, &stderr); code != 1 {
				t.Fatalf("exit=%d, want 1; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), c.stderr) {
				t.Fatalf("stderr must carry %q: %s", c.stderr, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("nothing may reach stdout: %q", stdout.String())
			}
			if c.file != "" {
				if _, err := os.Stat(c.file); !os.IsNotExist(err) {
					t.Fatalf("no file may be created on a refused target (stat err=%v)", err)
				}
			}
		})
	}
}

// TestCSVFilter: the entries of a CSV filter flag, trimmed; an empty value is
// no filter, a value without an entry an error (#698 point 14).
func TestCSVFilter(t *testing.T) {
	for _, c := range []struct {
		csv  string
		want []string
		ok   bool
	}{
		{"", nil, true},
		{"a", []string{"a"}, true},
		{" a, ,b ,", []string{"a", "b"}, true},
		{",", nil, false},
		{" ", nil, false},
		{" , ", nil, false},
	} {
		got, err := csvFilter("-scope", c.csv)
		if (err == nil) != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("csvFilter(%q) = %q, %v; want %q, ok %v", c.csv, got, err, c.want, c.ok)
		}
	}
}

// testFile writes a file of two rows; the scope of the second carries
// characters that act on a terminal.
func testFile(t *testing.T, path string) *arcfile.Index {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	w, err := arcfile.NewWriter(f, arcfile.Header{}, arcfile.WriterOptions{WindowBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	for i, scope := range []string{"plain", "\u009b31m\u202e\x7f"} {
		cols, err := json.Marshal(map[string]any{"id": fmt.Sprintf("01900000-0000-7000-8000-%012d", i), "created_at": "2026-12-01T10:00:00Z",
			"kind": "wire", "pipeline": "dream", "scopes": []string{scope}, "sensitivity": "internal"})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Write(&arcfile.Row{Columns: cols, Request: []byte("\x1b[2Jhello")}); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := w.Close(nil)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

// TestFileCommands: verify, index and show -file need no database, answer on
// stdout, and leave nothing on a terminal that acts on it.
func TestFileCommands(t *testing.T) {
	d := testtree.Scratch(t)
	good, bad := filepath.Join(d, "good.ctxarc"), filepath.Join(d, "bad.ctxarc")
	var buf bytes.Buffer
	if err := testFile(t, good).WriteJSON(&buf); err != nil {
		t.Fatal(err)
	}
	want := buf.Bytes()
	data, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	if err := os.WriteFile(bad, data, 0o600); err != nil {
		t.Fatal(err)
	}
	do := func(code int, args ...string) (stdout, stderr string) {
		t.Helper()
		var o, e bytes.Buffer
		if got := run(args, &o, &e); got != code {
			t.Fatalf("%q: exit %d, want %d: %s", args, got, code, e.String())
		}
		for _, r := range o.String() + e.String() {
			if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
				t.Errorf("%q printed %q", args, r)
			}
		}
		return o.String(), e.String()
	}

	out, _ := do(0, "verify", good)
	if !strings.HasPrefix(out, `{"whole":true,"rows":2,`) || !strings.Contains(out, `"version":2`) {
		t.Errorf("verify: %s", out)
	}
	if out, e := do(1, "verify", bad); out != "" || !strings.Contains(e, "damaged") {
		t.Errorf("verify of a damaged file: %q, %q", out, e)
	}
	if _, e := do(1, "verify", good, "-memory-mib", "9000000000000"); !strings.Contains(e, "-memory-mib") {
		t.Errorf("a limit past an int64: %q", e)
	}

	same := func(got []byte) {
		t.Helper()
		var g, w any
		if err := errors.Join(json.Unmarshal(got, &g), json.Unmarshal(want, &w)); err != nil || !reflect.DeepEqual(g, w) {
			t.Errorf("index %s (%v), want %s", got, err, want)
		}
	}
	out, _ = do(0, "index", good)
	same([]byte(out))
	target := filepath.Join(d, "good.ctxidx")
	do(0, "index", good, "-out", target)
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("index file at mode %04o", st.Mode().Perm())
	}
	packed, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	text, err := dec.DecodeAll(packed, nil)
	if err != nil {
		t.Fatal(err)
	}
	same(text)
	do(1, "index", "-out", target, good) // never over an existing file
	other := filepath.Join(d, "bad.ctxidx")
	do(1, "index", bad, "-out", other)
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Errorf("a damaged file left an index (stat: %v)", err)
	}

	out, e := do(0, "show", "-file", good, "-content")
	if strings.Count(out, "request: \\x1b[2Jhello\n") != 2 || !strings.Contains(e, `"rows":2`) {
		t.Errorf("show: %s%s", out, e)
	}
	if out, _ := do(0, "show", "-file", good, "-scope", "plain"); strings.Count(out, "\n") != 1 {
		t.Errorf("show -scope: %s", out)
	}
}
