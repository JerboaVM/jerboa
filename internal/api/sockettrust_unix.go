//go:build unix

package api

import (
	"os"
	"path/filepath"
	"syscall"
)

// socketDirPrivate reports whether no other unprivileged user could have put
// the socket at path: its directory belongs to this user or to root and no
// one else may write to it. A shared directory such as /tmp is not, since
// anyone can bind a socket there before the daemon does.
func socketDirPrivate(path string) bool {
	fi, err := os.Stat(filepath.Dir(path))
	if err != nil || !fi.IsDir() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	owner := int(st.Uid)
	return (owner == os.Getuid() || owner == 0) && fi.Mode().Perm()&0o022 == 0
}
