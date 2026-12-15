package builder

import (
	"os"
	"os/exec"
	"sync"
)

const sandboxExec = "/usr/bin/sandbox-exec"

var seatbeltProbe struct {
	once sync.Once
	ok   bool
}

// seatbeltAvailable reports whether sandbox-exec can confine a process here.
func seatbeltAvailable() bool {
	seatbeltProbe.once.Do(func() {
		seatbeltProbe.ok = exec.Command(sandboxExec, "-p", "(version 1)(allow default)", "/usr/bin/true").Run() == nil //nolint:noctx // a fixed probe
	})
	return seatbeltProbe.ok
}

// confine runs the step under sandbox-exec. Besides the project and its
// caches, it may write only to its private temporary directory: the
// per-user DARWIN_USER_CACHE_DIR is shared by every project and by the
// user's own builds, so Clang's module cache, the one Apple tools need
// there, is pointed at a cache of the project's own (toolCaches).
func confine(st Step, tmp string, sockets []string, name string, args []string) ([]string, bool) {
	if !seatbeltAvailable() {
		return nil, false
	}
	home, _ := os.UserHomeDir()
	profile := seatbeltProfile(st, hiddenPaths(home, st), []string{tmp}, sockets)
	return append([]string{sandboxExec, "-p", profile, name}, args...), true
}

func sandboxName() string {
	if seatbeltAvailable() {
		return "sandbox-exec"
	}
	return ""
}
