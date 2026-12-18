//go:build linux || (darwin && arm64)

package vm

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// shareConsole takes a shared flock on f, the daemon's own handle of a
// console file, waiting up to wait for it. Spark (0.3.1 and later) bounds a
// console file only when it can lock it exclusively, that is when nobody
// reads it: while the daemon holds this lock Spark never rewrites the file
// under it, and the daemon trims it itself (consoleTail.trim). The lock goes
// with the handle, so a daemon that dies lets Spark bound the file until the
// next daemon takes it over. False when the lock could not be had in time
// (Spark keeps it for as long as it copies the file's tail); the reader then
// relies on noticing a rewritten file (consoleTail.drain).
func shareConsole(f *os.File, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) //nolint:gosec // a file descriptor fits in an int
		if err == nil {
			return true
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return false
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(consolePollMin)
	}
}
