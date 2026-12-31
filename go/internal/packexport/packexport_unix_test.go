//go:build unix

package packexport

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestReceiveKeepsAPackAbovePublicPrivate: the ceiling the server names in
// the head decides the modes. A public pack has the modes the umask leaves,
// any other is its user's alone, and so is one whose ceiling is no level the
// receiver knows.
func TestReceiveKeepsAPackAbovePublicPrivate(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	for ceiling, want := range map[string]os.FileMode{"public": 0o755, "internal": 0o700, "personal": 0o700, "credentials": 0o700} {
		head := testHead
		head.Ceiling = ceiling
		line := block(idA, "one", "text\n")
		line.Block.Sensitivity = "public"
		body := answer(t, Line{Kind: KindHead, Head: &head}, line, Line{Kind: KindEnd, End: &End{Blocks: 1, LeftOut: map[string]int{}}})
		out := filepath.Join(t.TempDir(), "p")
		if _, err := Receive(body, Pack{Out: out, Name: "runbooks", Version: 1, Title: "t", License: "l"}); err != nil {
			t.Fatalf("ceiling %s: %v", ceiling, err)
		}
		file := want &^ 0o111
		for name, mode := range map[string]os.FileMode{"": want, "blocks": want, "pack.json": file, "blocks/" + idA + ".md": file} {
			if info, err := os.Stat(filepath.Join(out, name)); err != nil || info.Mode().Perm() != mode {
				t.Errorf("ceiling %s, %q: %v %v, want %v", ceiling, name, info, err, mode)
			}
		}
	}
}
