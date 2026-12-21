//go:build unix

package packfmt

import "syscall"

// mkfifo creates a named pipe: a file that blocks whoever opens it to read.
func mkfifo(path string) error { return syscall.Mkfifo(path, 0o644) }
