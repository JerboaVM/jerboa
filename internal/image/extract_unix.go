//go:build unix

package image

import (
	"os"
	"syscall"
)

type hardlinkID struct {
	dev uint64
	ino uint64
}

func fileHardlinkID(info os.FileInfo) (hardlinkID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink <= 1 {
		return hardlinkID{}, false
	}
	return hardlinkID{
		dev: uint64(st.Dev), //nolint:gosec // device IDs are opaque identifiers
		ino: uint64(st.Ino),
	}, true
}

func posixMode(info os.FileInfo) uint16 {
	m := uint16(info.Mode().Perm()) //nolint:gosec // Perm() is 9 bits (0o777)
	if info.Mode()&os.ModeSetuid != 0 {
		m |= 0o4000
	}
	if info.Mode()&os.ModeSetgid != 0 {
		m |= 0o2000
	}
	if info.Mode()&os.ModeSticky != 0 {
		m |= 0o1000
	}
	return m
}

func goModeFromPOSIX(m uint16) os.FileMode {
	mode := os.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		mode |= os.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	return mode
}
