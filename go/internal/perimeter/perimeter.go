// Package perimeter knows the places where no file with real prompts and
// answers may be written, whoever writes it: the DB-direct tools
// (internal/llmlogexport, internal/callarchive/export) and the server
// (internal/callarchive/cold).
//
// Source: https://github.com/GottZ/ctx
package perimeter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// sharedTempRoots are directories every process of the host can read.
var sharedTempRoots = []string{"/tmp", "/var/tmp", "/dev/shm"}

// SharedTempRoot is the shared temp root at or above real, "" when there is
// none. real is absolute and has its links resolved.
func SharedTempRoot(real string) string {
	for _, root := range sharedTempRoots {
		if real == root || strings.HasPrefix(real, root+string(filepath.Separator)) {
			return root
		}
	}
	return ""
}

// GitTreeRoot is the nearest directory at or above dir (an absolute path)
// that holds a .git entry: a directory, or the file a worktree or a
// submodule carries. "" when there is none up to the root.
func GitTreeRoot(dir string) (string, error) { return gitTreeRoot(dir, os.Lstat) }

// gitTreeRoot is GitTreeRoot over lstat: os.Lstat, or a test's view of the
// filesystem.
func gitTreeRoot(dir string, lstat func(string) (fs.FileInfo, error)) (string, error) {
	d := filepath.Clean(dir)
	for {
		_, err := lstat(filepath.Join(d, ".git"))
		if err == nil {
			return d, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", nil
		}
		d = parent
	}
}
