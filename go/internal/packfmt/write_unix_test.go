//go:build unix

package packfmt

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestWriterKeepsTheUmask: a pack is as private as its user's umask makes
// their other files, under 077 nobody else's and under 022 with the modes of
// any directory, and a pack made private (one above public) is its user's
// alone whatever the umask.
func TestWriterKeepsTheUmask(t *testing.T) {
	for _, c := range []struct {
		umask     int
		private   bool
		dir, file os.FileMode
	}{
		{0o077, false, 0o700, 0o600}, {0o022, false, 0o755, 0o644},
		// A pack above public is its user's alone under any umask.
		{0o022, true, 0o700, 0o600}, {0o000, true, 0o700, 0o600},
	} {
		origin := "manual"
		old := syscall.Umask(c.umask)
		out := filepath.Join(t.TempDir(), "p")
		w, err := NewWriter(out)
		if err == nil && c.private {
			w.Private()
		}
		if err == nil {
			err = w.AddBlock(Frontmatter{ID: writeIDA, Category: "c", Title: "t", Sensitivity: "credentials"}, []byte("text\n"))
		}
		if err == nil {
			err = w.AddBlock(Frontmatter{ID: writeIDB, Category: "c", Title: "t", Sensitivity: "credentials"}, []byte("text\n"))
		}
		if err == nil {
			err = w.AddLink(Link{Kind: KindStructural, Source: writeIDA, Target: writeIDB, Relationship: "references", Origin: &origin})
		}
		if err == nil {
			_, err = w.Finish(writeManifest())
		}
		if w != nil {
			_ = w.Close()
		}
		syscall.Umask(old)
		if err != nil {
			t.Fatalf("umask %03o, private %v: %v", c.umask, c.private, err)
		}
		for name, want := range map[string]os.FileMode{
			"": c.dir, "blocks": c.dir, "pack.json": c.file, "links.jsonl": c.file, "blocks/" + writeIDA + ".md": c.file,
		} {
			if info, err := os.Stat(filepath.Join(out, name)); err != nil || info.Mode().Perm() != want {
				t.Errorf("umask %03o, private %v, %q: %v %v, want %v", c.umask, c.private, name, info, err, want)
			}
		}
	}
}
