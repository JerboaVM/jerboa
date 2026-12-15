//go:build linux || (darwin && arm64)

package vm

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openOwnedImage opens path for reading as a disk image that owner may boot:
// a final symlink is refused, the open file must be regular, and unless owner
// is root or the daemon's own user it must be owned by owner. The checks are
// made on the open file, so the caller copies exactly what was checked.
func openOwnedImage(path string, owner uint32) (*os.File, error) {
	// O_NONBLOCK: opening a FIFO planted at the path must not block.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("image path %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("image path %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("image path %s is not a regular file", path)
	}
	if owner != 0 && owner != uint32(os.Getuid()) { //nolint:gosec // uids fit in 32 bits
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != owner {
			_ = f.Close()
			return nil, fmt.Errorf("image path %s is no longer owned by the user who ran the VM", path)
		}
	}
	return f, nil
}
