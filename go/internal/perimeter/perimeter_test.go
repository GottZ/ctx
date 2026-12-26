package perimeter

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGitTreeRoot: the nearest directory at or above dir with a .git entry
// (a directory, or a worktree's file), and "" when there is none up to the
// filesystem root. The tree under t.TempDir() decides the found cases
// wherever the temp dir lies. The "none" case used to rely on no .git above
// the temp dir, which holds under /tmp (CI) and not where go/gates.sh puts
// it (under the repo, so the walk found the checkout); it now walks the
// same tree through an lstat that shows nothing outside it and must run to
// the filesystem root and answer "".
func TestGitTreeRoot(t *testing.T) {
	base := t.TempDir()
	mk := func(p string) string {
		t.Helper()
		full := filepath.Join(base, p)
		if err := os.MkdirAll(full, 0o700); err != nil {
			t.Fatal(err)
		}
		return full
	}
	repo := mk("repo")
	mk("repo/.git")
	deep := mk("repo/a/b")
	wt := mk("wt")
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inWT := mk("wt/x")
	plain := mk("plain/c")

	for _, c := range []struct{ dir, want string }{
		{deep, repo},
		{repo, repo},
		{inWT, wt}, // a worktree's .git is a file
	} {
		got, err := GitTreeRoot(c.dir)
		if err != nil {
			t.Fatalf("GitTreeRoot(%s): %v", c.dir, err)
		}
		if got != c.want {
			t.Fatalf("GitTreeRoot(%s) = %q, want %q", c.dir, got, c.want)
		}
	}

	// No .git up to the root: outside base the view shows nothing.
	var asked []string
	onlyBase := func(p string) (fs.FileInfo, error) {
		asked = append(asked, p)
		if !strings.HasPrefix(p, base+string(filepath.Separator)) {
			return nil, fs.ErrNotExist
		}
		return os.Lstat(p)
	}
	got, err := gitTreeRoot(plain, onlyBase)
	if err != nil || got != "" {
		t.Fatalf("gitTreeRoot(%s) without a .git up to the root = %q, %v; want \"\"", plain, got, err)
	}
	root := base
	for filepath.Dir(root) != root {
		root = filepath.Dir(root)
	}
	if len(asked) == 0 || asked[len(asked)-1] != filepath.Join(root, ".git") {
		t.Fatalf("the walk stopped at %v, want it to end at %s", asked, filepath.Join(root, ".git"))
	}
}
