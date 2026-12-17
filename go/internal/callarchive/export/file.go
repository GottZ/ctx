package export

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/GottZ/ctx/internal/llmlogexport"
)

// Suffix is the file name ending of an export file; the repository's
// .gitignore names it too.
const Suffix = ".ctxarc"

// ErrSuffix reports a target whose name does not end in Suffix.
var ErrSuffix = errors.New("call archive export: target must end in " + Suffix)

// ErrGitTree reports a target inside a git working tree.
var ErrGitTree = errors.New("call archive export: target lies inside a git working tree")

// CheckTarget checks the export target before anything is opened: the name
// ends in Suffix, the directory passes the perimeter of the DB-direct tools
// (llmlogexport.CheckExportDir: it exists, carries no group or other bits
// and does not lie under a shared temp root), and, unless intoGitTree, no
// directory at or above it holds a .git entry, looked up both on the path as
// given and on the path with its symlinks resolved. A .git that cannot be
// looked up refuses as well.
func CheckTarget(path string, intoGitTree bool) error {
	if base := filepath.Base(path); !strings.HasSuffix(base, Suffix) || base == Suffix {
		return fmt.Errorf("%w: %s", ErrSuffix, path)
	}
	dir := filepath.Dir(path)
	if err := llmlogexport.CheckExportDir(dir); err != nil {
		return err
	}
	if intoGitTree {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGitTree, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGitTree, err)
	}
	for _, p := range []string{abs, real} {
		root, err := GitTreeRoot(p)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrGitTree, p, err)
		}
		if root != "" {
			return fmt.Errorf("%w: %s (.git in %s)", ErrGitTree, p, root)
		}
	}
	return nil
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

// CreateFile checks the target (CheckTarget) and creates it with
// llmlogexport.CreateExportFile: O_CREATE|O_EXCL, mode 0600. An existing
// file is never overwritten.
func CreateFile(path string, intoGitTree bool) (*os.File, error) {
	if err := CheckTarget(path, intoGitTree); err != nil {
		return nil, err
	}
	return llmlogexport.CreateExportFile(path)
}
