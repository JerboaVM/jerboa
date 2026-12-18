//go:build linux

package vm

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// consoleReleaseWait bounds how long the end of a VM waits for the
// processes Spark started under its supervisor (relay, VMM, network
// helpers) to let go of the console file, which they inherit as stdout.
// A variable so tests can shorten it.
var consoleReleaseWait = 30 * time.Second

// awaitConsoleReleased waits until no process but this one has f open. On
// Linux the supervisor's children outlive it for a moment when it is killed,
// with the VM's disks still open: the VM is not over until they are gone,
// as it was when the console was a pipe whose end the daemon read.
func awaitConsoleReleased(f *os.File) {
	fi, err := f.Stat()
	if err != nil {
		return
	}
	deadline := time.Now().Add(consoleReleaseWait)
	for consoleHeldElsewhere(fi) {
		if time.Now().After(deadline) {
			slog.Warn("vm: processes of an ended VM still hold its console", "path", f.Name(), "waited", consoleReleaseWait)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// consoleHeldElsewhere reports whether a process other than this one has the
// file fi open. Only this user's processes can be looked at, which is where
// the VMM runs.
func consoleHeldElsewhere(fi os.FileInfo) bool {
	self := os.Getpid()
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil || pid == self {
			continue
		}
		dir := filepath.Join("/proc", p.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if other, err := os.Stat(filepath.Join(dir, fd.Name())); err == nil && os.SameFile(fi, other) {
				return true
			}
		}
	}
	return false
}
