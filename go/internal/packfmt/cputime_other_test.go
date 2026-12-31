//go:build !linux

package packfmt

import "testing"

// threadCPU: no such counter is read here, and the test that asks for it
// compares nothing.
func threadCPU(*testing.T) (int64, bool) { return 0, false }
