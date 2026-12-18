//go:build linux

package vm

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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
// as it was when the console was a pipe whose end the daemon read. /proc is
// looked through once; then only the processes found holding the file are
// watched, and /proc again once they let go, for a child one of them started
// meanwhile.
func awaitConsoleReleased(f *os.File) {
	fi, err := f.Stat()
	if err != nil {
		return
	}
	deadline := time.Now().Add(consoleReleaseWait)
	holders := consoleHolders(fi)
	for len(holders) > 0 {
		if time.Now().After(deadline) {
			slog.Warn("vm: processes of an ended VM still hold its console", "path", f.Name(), "pids", holders, "waited", consoleReleaseWait)
			return
		}
		time.Sleep(20 * time.Millisecond)
		holders = slices.DeleteFunc(holders, func(pid int) bool { return !holdsFile(pid, fi) })
		if len(holders) == 0 {
			holders = consoleHolders(fi)
		}
	}
}

// consoleHolders returns the processes other than this one that have the
// file fi open. Only this user's processes can be looked at, which is where
// the VMM runs.
func consoleHolders(fi os.FileInfo) []int {
	self := os.Getpid()
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil || pid == self {
			continue
		}
		if holdsFile(pid, fi) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// holdsFile reports whether process pid has the file fi open.
func holdsFile(pid int, fi os.FileInfo) bool {
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	fds, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, fd := range fds {
		if other, err := os.Stat(filepath.Join(dir, fd.Name())); err == nil && os.SameFile(fi, other) {
			return true
		}
	}
	return false
}
