package cold

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/GottZ/ctx/internal/perimeter"
)

// disk is everything a run does to its directory. Names are of files in it,
// never paths.
type disk interface {
	// Create makes a new file, 0600, and fails when there is one of that name.
	Create(name string) (outFile, error)
	// Publish gives a file its final name and fails when there is a file of
	// that name already.
	Publish(from, to string) error
	// Replace gives a file a name that another one can have now: the marker, and a copy
	// of erasure orders.
	Replace(from, to string) error
	// Names are the names in the directory.
	Names() ([]string, error)
	// Sync makes the names of the directory last.
	Sync() error
	// Open opens a file to be read back from the disk, not from the memory it
	// was written in.
	Open(name string) (io.ReadCloser, error)
	// Stat says which file has a name now, and its size and time.
	Stat(name string) (fs.FileInfo, error)
	// Remove removes a file; one that is not there is no error.
	Remove(name string) error
	// Free is the space a file may still take; known is false where the system
	// does not say.
	Free() (bytes uint64, known bool, err error)
}

type outFile interface {
	io.Writer
	Sync() error
	Close() error
}

// directory is the real disk. It works on the directory that was opened, so
// neither a link in it nor another file system mounted over its path takes a
// name of a run anywhere else.
type directory struct {
	root *os.Root
	// What isTop says; neither, when the kernel does not say it.
	top, folder bool
}

// openDirectory opens dir after it has passed the perimeter of the call
// archive's files: it exists, is nobody else's to read, and lies neither under a
// shared temp root nor in a git working tree.
func openDirectory(dir string) (directory, error) {
	if !filepath.IsAbs(dir) {
		return directory{}, refuse("archive.cold_dir: %q is not an absolute path", dir)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return directory{}, refuse("archive.cold_dir: %v", err)
	}
	if root := perimeter.SharedTempRoot(real); root != "" {
		return directory{}, refuse("archive.cold_dir: %s lies under %s, which every process of the host can read", real, root)
	}
	if tree, err := perimeter.GitTreeRoot(real); err != nil {
		return directory{}, refuse("archive.cold_dir: is %s in a git working tree? %v", real, err)
	} else if tree != "" {
		return directory{}, refuse("archive.cold_dir: %s lies in a git working tree (.git in %s)", real, tree)
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return directory{}, refuse("archive.cold_dir: %v", err)
	}
	st, err := root.Stat(".")
	if err == nil && st.Mode().Perm()&0o077 != 0 {
		err = fmt.Errorf("%s has mode %04o: the files hold real prompts and answers, so it has to be 0700 and belong to the user ctxd runs as (uid %d)", real, st.Mode().Perm(), os.Getuid())
	}
	if err != nil {
		_ = root.Close()
		return directory{}, refuse("archive.cold_dir: %v", err)
	}
	d := directory{root: root}
	d.top, d.folder = isTop(root)
	return d, nil
}

// isTop says whether the directory is the top of a file system: a disk is mounted there, or
// a container was given the mount point of one. The folder below a disk that is not mounted
// never is. folder: it is not the top of one. Where the kernel does not say, it is neither.
func isTop(root *os.Root) (top, folder bool) {
	d, err := root.Open(".")
	if err != nil {
		return false, false
	}
	defer func() { _ = d.Close() }()
	at, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", d.Fd()))
	if err != nil {
		return false, false
	}
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", d.Fd()))
	if err != nil {
		return false, false
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, false
	}
	return topOfMount(string(info), string(mounts), at)
}

// topOfMount reads isTop out of what the kernel says (proc_pid_fdinfo(5),
// proc_pid_mountinfo(5)): the mount that the open directory is in has the top of its file
// system, "/", at this path.
func topOfMount(info, mounts, at string) (top, folder bool) {
	_, id, _ := strings.Cut(info, "mnt_id:")
	id, _, _ = strings.Cut(strings.TrimSpace(id), "\n")
	at = strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, `\`, `\134`).Replace(at)
	for line := range strings.Lines(mounts) {
		if f := strings.Fields(line); len(f) > 4 && f[0] == id {
			top = f[3] == "/" && f[4] == at
			return top, !top
		}
	}
	return false, false
}

func (d directory) Create(name string) (outFile, error) {
	return d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// Publish links and unlinks: a rename would take the name from a file that has
// it. A crash between the two leaves both names, both the attempt's own.
func (d directory) Publish(from, to string) error {
	if err := d.root.Link(from, to); err != nil {
		return err
	}
	return d.root.Remove(from)
}

func (d directory) Replace(from, to string) error { return d.root.Rename(from, to) }

func (d directory) Names() ([]string, error) {
	f, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	return names, errors.Join(err, f.Close())
}

func (d directory) Sync() error {
	f, err := d.root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (d directory) Open(name string) (io.ReadCloser, error) {
	f, err := d.root.Open(name)
	if err != nil {
		return nil, err
	}
	dropCache(f)
	return f, nil
}

func (d directory) Stat(name string) (fs.FileInfo, error) { return d.root.Stat(name) }

func (d directory) Remove(name string) error {
	if err := d.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d directory) Free() (uint64, bool, error) {
	f, err := d.root.Open(".")
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = f.Close() }()
	return freeSpace(f)
}

// write creates name, fills it and makes its content last. What fails leaves a
// file behind that the attempt's names cover.
func write(d disk, name string, fill func(io.Writer) error) error {
	f, err := d.Create(name)
	if err != nil {
		return err
	}
	if err := fill(f); err != nil {
		_ = f.Close()
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
