//go:build !unix

package api

import (
	"os"
	"path/filepath"
	"strings"
)

// socketDirPrivate reports whether the socket at path is inside this user's
// profile, which other users cannot write to.
func socketDirPrivate(path string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	rel, err := filepath.Rel(home, filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
