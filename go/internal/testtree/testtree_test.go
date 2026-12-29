package testtree

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestWalkDirPassesWhatComesAndGoes: a directory that is removed after the
// walk listed it is not an error, a dot directory is not entered, and
// everything else is seen.
func TestWalkDirPassesWhatComesAndGoes(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"a", "gone/below", ".scratch", "z"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a/a.go", "gone/below/g.go", ".scratch/s.go", "z/z.go"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The other process: its directory goes once the walk has met it.
	remove := func(path string) {
		if filepath.Base(path) == "gone" {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	walk := func(walkDir func(string, fs.WalkDirFunc) error) (files []string, err error) {
		err = walkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				remove(path)
				return nil
			}
			rel, err := filepath.Rel(root, path)
			files = append(files, filepath.ToSlash(rel))
			return err
		})
		return files, err
	}
	files, err := walk(WalkDir)
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if want := []string{"a/a.go", "z/z.go"}; !slices.Equal(files, want) {
		t.Errorf("WalkDir saw %v, want %v", files, want)
	}
	// The probe itself: the plain walk fails on the same tree.
	if err := os.MkdirAll(filepath.Join(root, "gone"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := walk(filepath.WalkDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("filepath.WalkDir over the same tree: %v, want fs.ErrNotExist — the probe removes nothing under the walk", err)
	}
}

// TestWalkDirKeepsTheOtherErrors: a missing root and an error of the
// callback come back as filepath.WalkDir returns them; a root whose own
// name begins with "." is walked.
func TestWalkDirKeepsTheOtherErrors(t *testing.T) {
	pass := func(_ string, _ fs.DirEntry, err error) error { return err }
	if err := WalkDir(filepath.Join(t.TempDir(), "none"), pass); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing root: %v, want fs.ErrNotExist", err)
	}
	dot := filepath.Join(t.TempDir(), ".dot")
	if err := os.Mkdir(dot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dot, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	if err := WalkDir(dot, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			return stop
		}
		return err
	}); !errors.Is(err, stop) {
		t.Errorf("the callback's error under a root named .dot: %v, want it back", err)
	}
}

// TestScratchLiesOutsideTheTree: the directory is empty, private, outside
// the module and the shared temp roots, wherever TMPDIR points, and gone
// after the test.
func TestScratchLiesOutsideTheTree(t *testing.T) {
	module, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	inTree := filepath.Join(module, "internal", "testtree")
	for _, tmp := range []string{"/tmp", inTree, t.TempDir()} {
		var dir string
		t.Run(tmp, func(t *testing.T) {
			t.Setenv("TMPDIR", tmp)
			dir = Scratch(t)
			st, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o700 {
				t.Errorf("%s has mode %04o, want 0700", dir, st.Mode().Perm())
			}
			for _, root := range append([]string{module}, sharedTempRoots...) {
				if strings.HasPrefix(dir, root+string(filepath.Separator)) {
					t.Errorf("%s lies under %s", dir, root)
				}
			}
		})
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s after the test: %v, want it gone", dir, err)
		}
	}
}
