package imageconfig

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// SYMBOLIC_LINK_FLAG_ALLOW_UNPRIVILEGED_CREATE, which x/sys/windows does not name.
const symbolicLinkAllowUnprivileged = 0x2

// guestSymlink makes link a symbolic link to the guest path target. It does
// not use os.Symlink, which turns every / of the target into \: burrow copies
// a link's target into the image byte for byte, and the guest would then
// look for a file named "\.jerboa\config\...". CreateSymbolicLinkW keeps a
// target that has no drive as it is given.
func guestSymlink(target, link string) error {
	t, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return &os.LinkError{Op: "symlink", Old: target, New: link, Err: err}
	}
	l, err := windows.UTF16PtrFromString(link)
	if err != nil {
		return &os.LinkError{Op: "symlink", Old: target, New: link, Err: err}
	}
	// Without Developer Mode only an elevated process may make links;
	// Windows before 10 1703 does not know the flag, as os.Symlink allows.
	err = windows.CreateSymbolicLink(l, t, symbolicLinkAllowUnprivileged)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		err = windows.CreateSymbolicLink(l, t, 0)
	}
	if err != nil {
		return &os.LinkError{Op: "symlink", Old: target, New: link, Err: err}
	}
	return nil
}
