package cold

import (
	"os"
	"runtime"
	"testing"

	"github.com/GottZ/ctx/internal/testtree"
)

// TestTheTopOfAFileSystem: the kernel says of a directory that it is open whether a disk is
// mounted there. In a container the directory is a mount as well when no disk is below it.
func TestTheTopOfAFileSystem(t *testing.T) {
	const mounts = `22 1 0:21 / /proc rw,nosuid - proc proc rw
41 1 8:2 / / rw,relatime shared:1 - ext4 /dev/sda2 rw
52 41 8:17 / /srv/the\040archive rw,relatime - ext4 /dev/sdb1 rw
61 41 8:2 /srv/archive /archive rw,relatime - ext4 /dev/sda2 rw
62 41 8:17 / /disk rw,relatime - ext4 /dev/sdb1 rw
63 41 8:17 /archive /folder rw,relatime - ext4 /dev/sdb1 rw
`
	for _, c := range []struct {
		what, id, at string
		top, folder  bool
	}{
		{"a disk", "52", "/srv/the archive", true, false},
		{"a folder on it", "52", "/srv/the archive/in it", false, true},
		{"the folder below a disk", "41", "/srv/archive", false, true},
		{"that folder, given to a container", "61", "/archive", false, true},
		{"a disk, given to a container", "62", "/disk", true, false},
		{"a folder on it, given to a container", "63", "/folder", false, true},
		{"a mount that is gone", "99", "/disk", false, false},
		{"no word of the mount", "", "/disk", false, false},
	} {
		if top, folder := topOfMount("pos:\t0\nflags:\t0100000\nmnt_id:\t"+c.id+"\nino:\t2\n", mounts, c.at); top != c.top || folder != c.folder {
			t.Errorf("%s: %v, %v", c.what, top, folder)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	for dir, want := range map[string]bool{"/proc": true, "/proc/sys/kernel": false, testtree.Scratch(t): false} {
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		if top, folder := isTop(root); top != want || folder == want {
			t.Errorf("%s: %v, %v", dir, top, folder)
		}
		_ = root.Close()
	}
}
