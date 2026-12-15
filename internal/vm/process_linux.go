package vm

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
)

// processOwnsVM reports whether the live process pid is the Spark supervisor
// of vmID, started with the VM's own API socket.
func processOwnsVM(pid int, vmID string) bool { return processIsNativeFCSupervisor(pid, vmID) }

func processIsNativeFCSupervisor(pid int, vmID string) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || !cmdlineOwnsVM(data, nativeFCSocketPath(vmID)) {
		return false
	}
	// The daemon starts its supervisors as its own user: a process of another
	// user with the same arguments is not one of them.
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	uid, ok := statusRealUID(status)
	return ok && uid == os.Getuid()
}

// statusRealUID returns the real uid in the "Uid:" line of a
// /proc/<pid>/status file.
func statusRealUID(status []byte) (int, bool) {
	for _, line := range bytes.Split(status, []byte("\n")) {
		rest, ok := bytes.CutPrefix(line, []byte("Uid:"))
		if !ok {
			continue
		}
		fields := bytes.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		uid, err := strconv.Atoi(string(fields[0]))
		return uid, err == nil
	}
	return 0, false
}

// findNativeFCSupervisor returns the pid of a live Spark supervisor of vmID,
// or 0 when there is none. It is for a VMM whose pid was never recorded: the
// API socket on its command line names the VM, as processOwnsVM checks.
func findNativeFCSupervisor(vmID string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		if processIsNativeFCSupervisor(pid, vmID) {
			return pid
		}
	}
	return 0
}

// cmdlineOwnsVM reports whether cmdline, the NUL-separated arguments of a
// process as /proc/<pid>/cmdline holds them, is that of the Spark supervisor
// whose API socket is sock (the argument after --api-sock). The socket is
// named after the VM, so a process that took the PID of a VMM that died does
// not match.
func cmdlineOwnsVM(cmdline []byte, sock string) bool {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	for i, arg := range args {
		if sock != "" && string(arg) == "--api-sock" && i+1 < len(args) && string(args[i+1]) == sock {
			return true
		}
	}
	return false
}
