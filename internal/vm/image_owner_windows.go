//go:build windows && amd64

package vm

import (
	"fmt"
	"os"
)

// openOwnedImage refuses: on Windows the daemon accepts no image path for
// another user, so no VM records an image owner.
func openOwnedImage(path string, _ uint32) (*os.File, error) {
	return nil, fmt.Errorf("image path %s: per-user image paths are not supported on Windows", path)
}
