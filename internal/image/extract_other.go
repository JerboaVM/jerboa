//go:build !unix

package image

import "os"

type hardlinkID struct{}

func fileHardlinkID(os.FileInfo) (hardlinkID, bool) {
	return hardlinkID{}, false
}

func posixMode(info os.FileInfo) uint16 {
	return uint16(info.Mode().Perm()) //nolint:gosec // Perm() is 9 bits (0o777)
}

func goModeFromPOSIX(m uint16) os.FileMode {
	return os.FileMode(m & 0o777)
}
