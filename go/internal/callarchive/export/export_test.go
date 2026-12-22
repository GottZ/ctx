package export

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/llmlogexport"
)

func TestEscapeTerminal(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain ascii", "hello world 123", "hello world 123"},
		{"newline tab cr", "a\nb\tc\r", `a\x0ab\x09c\x0d`},
		{"clear screen", "\x1b[2J", `\x1b[2J`},
		{"osc title", "\x1b]0;pwned\x07", `\x1b]0;pwned\x07`},
		{"nul and del", "\x00\x7f", `\x00\x7f`},
		{"c1 csi", "\u009b31m", `\xc2\x9b31m`},
		{"bidi override", "a\u202eb", `a\xe2\x80\xaeb`},
		{"bidi isolate", "\u2066x\u2069", `\xe2\x81\xa6x\xe2\x81\xa9`},
		{"line separator", "a\u2028b", `a\xe2\x80\xa8b`},
		{"invalid utf8", "\xff\xfe", `\xff\xfe`},
		{"truncated rune", "ab\xc3", `ab\xc3`},
		{"backslash", `a\x1b`, `a\\x1b`},
		{"valid utf8 stays", "grüße 日本 🙂 \ufffd", "grüße 日本 🙂 \ufffd"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := EscapeTerminal([]byte(c.in))
			if got != c.want {
				t.Fatalf("EscapeTerminal(%q) = %q, want %q", c.in, got, c.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("output is not valid UTF-8: %q", got)
			}
			for i := 0; i < len(got); i++ {
				if got[i] < 0x20 || got[i] == 0x7f {
					t.Fatalf("output byte %d is a control byte 0x%02x: %q", i, got[i], got)
				}
			}
		})
	}
}

// TestEscapeTerminalEveryByte runs every single byte through the escape: no
// output may carry a C0 byte, DEL or a C1 rune.
func TestEscapeTerminalEveryByte(t *testing.T) {
	for c := range 256 {
		got := EscapeTerminal([]byte{byte(c)})
		for _, r := range got {
			if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
				t.Fatalf("byte 0x%02x escaped to %q, which still carries a control rune", c, got)
			}
		}
	}
}

func TestCapped(t *testing.T) {
	if got := capped(nil, 10); got != "<null>" {
		t.Fatalf("nil: %q", got)
	}
	if got := capped([]byte("short"), 10); got != "short" {
		t.Fatalf("short: %q", got)
	}
	// "ä" is two bytes; a cut at 3 falls inside the second rune and backs
	// off to 2.
	if got := capped([]byte("ääää"), 3); got != "ä [cut: 2 of 8 bytes]" {
		t.Fatalf("rune boundary: %q", got)
	}
	if got := capped([]byte("\x1b[2Jxyz"), 4); got != `\x1b[2J [cut: 4 of 7 bytes]` {
		t.Fatalf("escaped cut: %q", got)
	}
}

func TestAdmittedSQLMatchesList(t *testing.T) {
	for _, s := range admittedSensitivities {
		if !strings.Contains(admittedSQL, "'"+s+"'") {
			t.Fatalf("admittedSQL misses %q: %s", s, admittedSQL)
		}
	}
	if n := strings.Count(admittedSQL, "'"); n != 2*len(admittedSensitivities) {
		t.Fatalf("admittedSQL lists another set than admittedSensitivities: %s", admittedSQL)
	}
	for _, s := range []*string{nil, ptr("credentials"), ptr(""), ptr("PUBLIC"), ptr("mystery")} {
		if admitted(s) {
			t.Fatalf("admitted(%v) must be false (fail-closed)", s)
		}
	}
	for _, s := range admittedSensitivities {
		if !admitted(ptr(s)) {
			t.Fatalf("admitted(%q) must be true", s)
		}
	}
}

func ptr(s string) *string { return &s }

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

// localDir is a 0700 directory under the working directory: outside the
// shared temp roots, so the perimeter of llmlogexport lets it through.
func localDir(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	d, err := os.MkdirTemp(cwd, ".ctxarc-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCheckTarget(t *testing.T) {
	d := localDir(t)
	// The test's own git tree: a .git in d, the target one level below. It
	// does not depend on the checkout this test runs in.
	if err := os.Mkdir(filepath.Join(d, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(d, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("suffix", func(t *testing.T) {
		for _, p := range []string{filepath.Join(sub, "x.jsonl"), filepath.Join(sub, Suffix), filepath.Join(sub, "x.ctxarc.zst")} {
			if err := CheckTarget(p, true); !errors.Is(err, ErrSuffix) {
				t.Fatalf("%s: want ErrSuffix, got %v", p, err)
			}
		}
	})
	t.Run("git tree refused", func(t *testing.T) {
		err := CheckTarget(filepath.Join(sub, "x.ctxarc"), false)
		if !errors.Is(err, ErrGitTree) {
			t.Fatalf("want ErrGitTree, got %v", err)
		}
		if !strings.Contains(err.Error(), d) {
			t.Fatalf("the error must name the tree's root %s: %v", d, err)
		}
	})
	t.Run("git tree allowed by the switch", func(t *testing.T) {
		if err := CheckTarget(filepath.Join(sub, "x.ctxarc"), true); err != nil {
			t.Fatalf("with intoGitTree: %v", err)
		}
	})
	t.Run("git tree through a symlink", func(t *testing.T) {
		outside := t.TempDir()
		link := filepath.Join(outside, "link")
		if err := os.Symlink(sub, link); err != nil {
			t.Fatal(err)
		}
		// The link lies under /tmp, but resolves into d: the perimeter
		// judges the resolved path, the git check both.
		if err := CheckTarget(filepath.Join(link, "x.ctxarc"), false); !errors.Is(err, ErrGitTree) {
			t.Fatalf("want ErrGitTree through the symlink, got %v", err)
		}
	})
	t.Run("git tree behind a symlink and ..", func(t *testing.T) {
		outside := t.TempDir()
		inner := filepath.Join(sub, "inner")
		if err := os.Mkdir(inner, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(inner, filepath.Join(outside, "link")); err != nil {
			t.Fatal(err)
		}
		// outside/link/.. is sub, inside d's tree, and not outside.
		if err := CheckTarget(outside+"/link/../x.ctxarc", false); !errors.Is(err, ErrGitTree) {
			t.Fatalf("want ErrGitTree, got %v", err)
		}
	})
	t.Run("perimeter: group bits", func(t *testing.T) {
		open := filepath.Join(d, "open")
		if err := os.Mkdir(open, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(open, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := CheckTarget(filepath.Join(open, "x.ctxarc"), true); !errors.Is(err, llmlogexport.ErrExportPerimeter) {
			t.Fatalf("want ErrExportPerimeter, got %v", err)
		}
	})
	t.Run("perimeter: /tmp", func(t *testing.T) {
		// /tmp itself, not t.TempDir(): TMPDIR may point elsewhere (the
		// test server sets it per run).
		tmp, err := os.MkdirTemp("/tmp", "ctxarc-perimeter-")
		if err != nil {
			t.Skipf("no /tmp on this host: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		if err := os.Chmod(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := CheckTarget(filepath.Join(tmp, "x.ctxarc"), true); !errors.Is(err, llmlogexport.ErrExportPerimeter) {
			t.Fatalf("want ErrExportPerimeter, got %v", err)
		}
	})
}

func TestCreateFileModeAndExcl(t *testing.T) {
	d := localDir(t)
	if err := os.Mkdir(filepath.Join(d, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(d, "a.ctxarc")

	if f, err := CreateFile(target, false); err == nil {
		_ = f.Close()
		t.Fatal("CreateFile inside a git tree must fail without intoGitTree")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("a refused target must not be created (stat: %v)", err)
	}

	f, err := CreateFile(target, true)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := f.WriteString("first"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %04o, want 0600", st.Mode().Perm())
	}

	if f2, err := CreateFile(target, true); err == nil {
		_ = f2.Close()
		t.Fatal("second create must fail (O_EXCL)")
	} else if !errors.Is(err, os.ErrExist) {
		t.Fatalf("second create: want os.ErrExist, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "first" {
		t.Fatalf("the existing file was touched: %q", got)
	}
}

// TestCreateFileChecksWhereTheFileLands is #698 point 13 at the .ctxarc
// target: with a symlink before "..", the check and the create name the same
// directory.
func TestCreateFileChecksWhereTheFileLands(t *testing.T) {
	d, err := filepath.EvalSymlinks(localDir(t))
	if err != nil {
		t.Fatal(err)
	}
	from := filepath.Join(d, "from")
	other := filepath.Join(d, "other")
	for _, p := range []string{from, filepath.Join(other, "sub")} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(other, "sub"), filepath.Join(from, "link")); err != nil {
		t.Fatal(err)
	}
	path := from + "/link/../x.ctxarc" // no Join: it would cut the link away
	target := filepath.Join(other, "x.ctxarc")

	if err := os.Chmod(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckTarget(path, true); !errors.Is(err, llmlogexport.ErrExportPerimeter) {
		t.Errorf("CheckTarget with %s at 0755: want ErrExportPerimeter, got %v", other, err)
	}
	if f, err := CreateFile(path, true); !errors.Is(err, llmlogexport.ErrExportPerimeter) {
		if err == nil {
			_ = f.Close()
		}
		t.Errorf("CreateFile with %s at 0755: want ErrExportPerimeter, got %v", other, err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("a refused target was created (lstat: %v)", err)
	}

	if err := os.Chmod(other, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := CreateFile(path, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if f.Name() != target {
		t.Errorf("Name() = %s, want %s (cmd/ctx-callarchive removes a failed export by it)", f.Name(), target)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Error(err)
	}
}
