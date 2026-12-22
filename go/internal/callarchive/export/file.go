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
// ends in Suffix, the directory the file would land in passes the perimeter
// of the DB-direct tools (llmlogexport.CheckExportTarget: it exists, carries
// no group or other bits and does not lie under a shared temp root), and,
// unless intoGitTree, no directory at or above it holds a .git entry, looked
// up both on the path as written (cut lexically, so a link in a working tree
// refuses too) and at the directory the file would land in. A .git that
// cannot be looked up refuses as well.
func CheckTarget(path string, intoGitTree bool) error {
	_, err := resolveTarget(path, intoGitTree)
	return err
}

// resolveTarget is CheckTarget and the path it judged: resolved once, as an
// open resolves it.
func resolveTarget(path string, intoGitTree bool) (string, error) {
	if base := filepath.Base(path); !strings.HasSuffix(base, Suffix) || base == Suffix {
		return "", fmt.Errorf("%w: %s", ErrSuffix, path)
	}
	target, err := llmlogexport.CheckExportTarget(path)
	if err != nil {
		return "", err
	}
	if intoGitTree {
		return target, nil
	}
	abs, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrGitTree, err)
	}
	for _, p := range []string{abs, filepath.Dir(target)} {
		root, err := GitTreeRoot(p)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrGitTree, p, err)
		}
		if root != "" {
			return "", fmt.Errorf("%w: %s (.git in %s)", ErrGitTree, p, root)
		}
	}
	return target, nil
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

// CreateFile checks the target (CheckTarget) and creates it, at the path the
// check resolved, with llmlogexport.CreateExportFile: O_CREATE|O_EXCL, mode
// 0600. An existing file is never overwritten. The file's Name is that path.
func CreateFile(path string, intoGitTree bool) (*os.File, error) {
	target, err := resolveTarget(path, intoGitTree)
	if err != nil {
		return nil, err
	}
	return llmlogexport.CreateExportFile(target)
}
