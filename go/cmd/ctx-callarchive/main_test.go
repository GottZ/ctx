package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// localDir is a 0700 directory under the working directory, outside the
// shared temp roots.
func localDir(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	d, err := os.MkdirTemp(cwd, ".callarchive-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestRunExitWithoutDB pins the exit code contract on every path that needs
// no database: usage, flags and the perimeter end the run with 1 before the
// boot, and a refused target leaves no file behind.
func TestRunExitWithoutDB(t *testing.T) {
	d := localDir(t)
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
