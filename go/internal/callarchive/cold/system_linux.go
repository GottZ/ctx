package cold

import (
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// dropCache asks the kernel to forget the pages of f, which has been synced: what
// is read next then comes from the disk. A file system that does not take the
// advice reads from memory; the check then covers the write and not the medium.
func dropCache(f *os.File) {
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}

func freeSpace(dir *os.File) (uint64, bool, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &st); err != nil {
		return 0, false, err
	}
	return st.Bavail * uint64(st.Bsize), true, nil //nolint:gosec // G115: a block size is positive
}

// ownerOf is the user that st belongs to.
func ownerOf(st fs.FileInfo) (uid int, known bool) {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return int(s.Uid), true
	}
	return 0, false
}

// containerMemory is the memory limit of the container the process runs in, 0
// when it has none or does not say (cgroup v2, seen from inside).
func containerMemory() int64 {
	b, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0 // "max"
	}
	return n
}
