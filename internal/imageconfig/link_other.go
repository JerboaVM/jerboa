//go:build !windows

package imageconfig

import "os"

// guestSymlink makes link a symbolic link to the guest path target.
func guestSymlink(target, link string) error {
	return os.Symlink(target, link)
}
