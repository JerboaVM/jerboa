//go:build windows

package apiserver

import (
	"io/fs"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// allocated returns the length of a file. Volumes and VM disks are sparse,
// so on Windows this overstates what they hold: reading the allocated size
// needs the file's path (GetCompressedFileSize), which callers do not pass.
func allocated(info fs.FileInfo) int64 {
	return info.Size()
}

// statfsSpace returns the size and the space available to the daemon on the
// filesystem holding dir, or zeros when it cannot tell.
func statfsSpace(dir string) (total, free int64) {
	if dir == "" {
		return 0, 0
	}
	name, err := windows.UTF16PtrFromString(filepath.Clean(dir))
	if err != nil {
		return 0, 0
	}
	var avail, size, all uint64
	if err := windows.GetDiskFreeSpaceEx(name, &avail, &size, &all); err != nil {
		return 0, 0
	}
	return int64(size), int64(avail) //nolint:gosec // disk sizes fit in int64
}
