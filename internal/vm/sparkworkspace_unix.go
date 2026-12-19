//go:build linux || (darwin && arm64)

package vm

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// removeSparkWorkspaces removes the workspaces the Spark supervisor that ran
// as pid left in its temporary directory. Spark stages a VM in
// "$TMPDIR/spark-<pid>-<8 hex digits>" (0700; its config.json and the
// private copies of its drives) and removes it when it exits cleanly; one
// that is killed (stop --force, kill -9) cannot, and Spark only sweeps such
// leftovers when it next starts. The daemon removes them as soon as it sees
// the VMM dead. The VMM's TMPDIR is the daemon's (childproc.Minimal) or,
// with a configured runtime directory, <runtime-dir>/spark (vmmTempDir):
// both are looked in (vmmTempDirs).
//
// Only a directory whose name is exactly that of pid's workspace, that is
// this user's and that nobody else can enter is removed, and only while no
// process pid exists: a workspace of another Spark, of another user, or one
// planted under a matching name is left alone.
func removeSparkWorkspaces(pid int) {
	if pid <= 0 || processAlive(pid) {
		return
	}
	for _, base := range vmmTempDirs() {
		removeSparkWorkspacesIn(base, pid)
	}
}

func removeSparkWorkspacesIn(base string, pid int) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	prefix := "spark-" + strconv.Itoa(pid) + "-"
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || !isSparkWorkspaceSuffix(suffix) {
			continue
		}
		path := filepath.Join(base, e.Name())
		fi, err := os.Lstat(path)
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Geteuid() {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			slog.Debug("vm: remove the workspace of an ended Spark", "path", path, "err", err)
		}
	}
}

// isSparkWorkspaceSuffix reports whether s is the part of a Spark workspace
// name after its pid: eight lowercase hexadecimal digits.
func isSparkWorkspaceSuffix(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
