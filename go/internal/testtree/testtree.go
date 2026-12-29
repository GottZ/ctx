// Package testtree keeps the tests that read the module's source tree and
// the tests that need a directory of their own out of each other's way.
//
// go test runs the test binaries of several packages at once. A census test
// walks the whole tree while the tests of another package run; a directory
// those make in the tree and remove again can be gone between the moment
// the walk lists it and the moment it reads it ("readdirent
// …/export/.ctxarc-test-…: no such file or directory", issue #369). Scratch
// is a private directory outside the tree, WalkDir a walk that is not
// disturbed by what comes and goes in it.
//
// Test helper only: no production code imports it.
package testtree

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WalkDir is filepath.WalkDir for a source tree that other processes write
// in: a directory below root whose name begins with "." is not entered (the
// go command does not read it either), and what is gone by the time it is
// read is not there. A root that does not exist stays an error, and so does
// every other failure.
func WalkDir(root string, fn fs.WalkDirFunc) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path != root {
			if d != nil && d.IsDir() && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
		}
		return fn(path, d, err)
	})
}

// sharedTempRoots are the temp directories of the host that every process
// shares. The export perimeter of llmlogexport refuses them, so a test that
// needs a directory it lets through cannot take t.TempDir.
var sharedTempRoots = []string{"/tmp", "/var/tmp", "/dev/shm"}

// Scratch is an empty directory of mode 0700 for the duration of the test,
// outside the shared temp roots and outside the source tree the test runs
// in: under TMPDIR if that is such a place, else under the user's cache
// directory.
func Scratch(t testing.TB) string {
	t.Helper()
	module, err := moduleRoot()
	if err != nil {
		t.Fatalf("testtree: %v", err)
	}
	bases := []string{os.TempDir()}
	cache, cacheErr := os.UserCacheDir()
	if cacheErr == nil {
		bases = append(bases, cache)
	}
	for _, base := range bases {
		dir, ok, err := scratchIn(base, module)
		if err != nil {
			t.Fatalf("testtree: %v", err)
		}
		if ok {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
	}
	t.Fatalf("testtree: neither TMPDIR nor the user's cache directory lies outside %v and %s: %v (cache directory: %v)", sharedTempRoots, module, bases, cacheErr)
	return ""
}

// scratchIn makes the directory of Scratch in base; ok is false when base
// lies where Scratch must not make one.
func scratchIn(base, module string) (dir string, ok bool, err error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", false, err
	}
	// Resolved: the perimeter and the tests compare resolved paths.
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", false, err
	}
	for _, root := range append([]string{module}, sharedTempRoots...) {
		if real == root || strings.HasPrefix(real, root+string(filepath.Separator)) {
			return "", false, nil
		}
	}
	dir, err = os.MkdirTemp(real, "ctx-test-*")
	return dir, err == nil, err
}

// moduleRoot is the directory with the go.mod above the working directory
// of the test binary, which is its package's directory.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the working directory")
		}
		dir = parent
	}
}
