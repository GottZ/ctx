//go:build !linux

package cold

import (
	"io/fs"
	"os"
)

func dropCache(*os.File) {}

func freeSpace(*os.File) (uint64, bool, error) { return 0, false, nil }

func ownerOf(fs.FileInfo) (int, bool) { return 0, false }

func containerMemory() int64 { return 0 }
