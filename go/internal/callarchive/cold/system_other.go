//go:build !linux

package cold

import "os"

func dropCache(*os.File) {}

func freeSpace(*os.File) (uint64, bool, error) { return 0, false, nil }

func containerMemory() int64 { return 0 }
