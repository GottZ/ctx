//go:build !unix

package packfmt

import "errors"

// mkfifo has no counterpart here; the tests that need a named pipe skip.
func mkfifo(string) error { return errors.ErrUnsupported }
