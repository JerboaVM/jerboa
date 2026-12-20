//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// vmRuntimeDir returns a per-user, 0700 directory for VMM sockets, configs
// and logs, creating it on demand. Keeping them in a private directory rather
// than directly under a world-writable temp dir stops another local process
// from name-squatting a path between cleanup and the VMM's bind. A directory
// at the expected path that is not ours (another owner, a symlink, open
// permissions) is never used: the daemon falls back to a fresh private one,
// and when it cannot make one either it fails closed with an error rather
// than use the rejected path. Only a private directory is remembered, so a
// transient failure (a full temp dir) is retried on the next call.
//
// The remembered directory is checked again on every call: a temp-dir
// cleaner (systemd-tmpfiles, macOS's periodic /tmp sweep, a user's rm) can
// remove it under a long-running daemon, and every later bind in it would
// then fail with "no such file or directory" until the daemon restarted. It
// is made again at the same path, so running VMs, whose socket and log paths
// runtimeDirPath names from it, keep one directory for their whole life. Only
// when that path cannot be ours again (someone else took it after it was
// removed) is a new one chosen; the running VMs' entries went with the old
// directory anyway.
func vmRuntimeDir() (string, error) {
	runtimeDir.mu.Lock()
	defer runtimeDir.mu.Unlock()
	if runtimeDir.path != "" {
		err := checkPrivateDir(runtimeDir.path)
		if err == nil {
			return runtimeDir.path, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			// EEXIST means something else took the path since: the check
			// below then refuses it unless it is ours.
			if mkErr := os.Mkdir(runtimeDir.path, 0o700); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				err = fmt.Errorf("make removed runtime dir again: %w", mkErr)
			} else if again := checkPrivateDir(runtimeDir.path); again == nil {
				slog.Warn("vm runtime dir was removed, made it again", "dir", runtimeDir.path)
				return runtimeDir.path, nil
			} else {
				err = again
			}
		}
		if runtimeDir.configured {
			// The operator chose this directory so that VMs outlive the
			// daemon: one somewhere else would hide them from the next one.
			return "", fmt.Errorf("vm runtime dir %s cannot be used: %w", runtimeDir.path, err)
		}
		slog.Warn("vm runtime dir cannot be used any more, choosing a new one", "dir", runtimeDir.path, "err", err)
		runtimeDir.path = ""
	}
	dir, err := resolveRuntimeDir(os.TempDir(), os.Getuid(), os.MkdirTemp)
	if err != nil {
		return "", err
	}
	runtimeDir.path = dir
	return dir, nil
}

// resolveRuntimeDir picks the private runtime directory under base: the
// predictable <base>/jerboa-run-<uid> when it is ours, else a fresh one made
// with mkdirTemp. It never returns a directory that failed checkPrivateDir.
func resolveRuntimeDir(base string, uid int, mkdirTemp func(dir, pattern string) (string, error)) (string, error) {
	dir := expectedRuntimeDir(base, uid)
	_ = os.Mkdir(dir, 0o700)
	err := checkPrivateDir(dir)
	if err == nil {
		return dir, nil
	}
	slog.Warn("vm runtime dir is not private, using a new one", "dir", dir, "err", err)
	fresh, tempErr := mkdirTemp(base, "jerboa-run-")
	if tempErr != nil {
		return "", fmt.Errorf("vm runtime dir: %s is not private (%w) and no private one could be made: %w", dir, err, tempErr)
	}
	if err := checkPrivateDir(fresh); err != nil {
		return "", fmt.Errorf("vm runtime dir: %w", err)
	}
	return fresh, nil
}

func expectedRuntimeDir(base string, uid int) string {
	return filepath.Join(base, fmt.Sprintf("jerboa-run-%d", uid))
}

// runtimeDirPath is vmRuntimeDir for code that only names paths in it: the
// socket, config and log helpers, and recovery matching a live VMM's command
// line. Everything that creates or binds an entry there (QEMU and Firecracker
// Start, snapshot restore) calls vmRuntimeDir first and refuses to go on
// without a private directory, so the expected path this returns when none
// could be made is only compared against or cleaned up, never written
// through.
//
// Once a directory has been chosen it returns it as it is, without checking
// or making it again: naming a path has no side effects, and a VM started in
// that directory is stopped and cleaned up there.
func runtimeDirPath() string {
	runtimeDir.mu.Lock()
	chosen := runtimeDir.path
	runtimeDir.mu.Unlock()
	if chosen != "" {
		return chosen
	}
	dir, err := vmRuntimeDir()
	if err != nil {
		return expectedRuntimeDir(os.TempDir(), os.Getuid())
	}
	return dir
}

var runtimeDir struct {
	mu   sync.Mutex
	path string
	// configured is set by SetRuntimeDir: path is then never replaced.
	configured bool
}

// SetRuntimeDir makes dir the VM runtime directory instead of
// <TMPDIR>/jerboa-run-<uid>. The daemon calls it before it restores VMs, so
// that a service manager can give it a directory that outlives the daemon
// and none of its other temporary files (systemd's RuntimeDirectory= with
// RuntimeDirectoryPreserve=yes): the API sockets, consoles and network
// sockets of the VMs that keep running while the daemon restarts must be
// where the next daemon looks for them. dir must be absolute; it is made if
// missing, and refused unless it is a directory of this user that others
// cannot enter (its mode is narrowed to 0700 when it is wider).
func SetRuntimeDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("vm runtime dir %q is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make vm runtime dir: %w", err)
	}
	if err := checkPrivateDir(dir); err != nil {
		return fmt.Errorf("vm runtime dir: %w", err)
	}
	runtimeDir.mu.Lock()
	defer runtimeDir.mu.Unlock()
	runtimeDir.path = dir
	runtimeDir.configured = true
	return nil
}

// checkPrivateDir reports an error unless dir is a real directory owned by
// this user and closed to others. Its errors name dir, not what it is for:
// the caller says that.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("check private dir: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if uid, foreign := runtimeDirOwner(fi); foreign {
		return fmt.Errorf("%s is owned by uid %d", dir, uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("restrict %s to its owner: %w", dir, err)
		}
	}
	return nil
}

// fcConfigBase is where a VM's Spark config directory (jerboa-fc-<id>-*) is
// made: in the runtime directory the operator configured, so that it stays
// with the VM when the daemon restarts (a systemd service's private /tmp
// goes with the daemon), else in the temp dir, as before.
func fcConfigBase() (string, error) {
	runtimeDir.mu.Lock()
	configured := runtimeDir.configured
	runtimeDir.mu.Unlock()
	if !configured {
		return os.TempDir(), nil
	}
	return vmRuntimeDir()
}

// fcConfigDirs returns the Spark config directories of VM id: in the
// configured runtime directory and in the temp dir, where a daemon without
// one made them.
func fcConfigDirs(id string) []string {
	pattern := "jerboa-fc-" + id + "-*"
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), pattern))
	runtimeDir.mu.Lock()
	configured, dir := runtimeDir.configured, runtimeDir.path
	runtimeDir.mu.Unlock()
	if configured {
		more, _ := filepath.Glob(filepath.Join(dir, pattern))
		dirs = append(dirs, more...)
	}
	return dirs
}

// vmmsOutliveByDefault is whether VMs outlive the daemon without a
// configured runtime directory: on macOS the runtime directory is in the
// daemon's TMPDIR, which launchd gives the next daemon too, and that daemon
// already takes the VMs it finds running over. On Linux the VMs outlive the
// daemon only with --runtime-dir (a systemd service's private /tmp goes with
// the daemon), and on Windows they end with it. A variable so tests can
// exercise each platform's behavior.
var vmmsOutliveByDefault = runtime.GOOS == "darwin"

// OutlivesDaemon reports whether the Spark processes of running VMs are
// left running when the daemon exits, for the next daemon to take over: their
// context is not the daemon's (vmmContext) and they are not in its process
// group (detachVMM), so neither a daemon that shuts down nor one that is
// killed, nor a service manager that ends its process group, ends them.
//
// The daemon then stops them itself when it shuts down, unless it was asked
// to leave them running for the daemon that replaces it (a restart or an
// upgrade): see apiserver.Server.StopVMsOnShutdown.
func OutlivesDaemon() bool {
	if vmmsOutliveByDefault {
		return true
	}
	runtimeDir.mu.Lock()
	defer runtimeDir.mu.Unlock()
	return runtimeDir.configured
}

// CanOutliveDaemon reports whether v, if it is running, can keep running
// while the daemon restarts. On Linux a VM with resource limits cannot: its
// cgroup is under the service's own, which systemd needs back without
// controllers to start the next daemon (ReleaseServiceCgroup).
func CanOutliveDaemon(v *VM) bool {
	if !OutlivesDaemon() {
		return false
	}
	return runtime.GOOS != "linux" || (v.Cfg.CPUShares == 0 && v.Cfg.MemoryMax <= 0)
}

// vmmContext is the context a VM's Spark process is started with. Spark is
// killed when it is canceled, and the daemon cancels its own as it shuts
// down: when VMs outlive the daemon (OutlivesDaemon) their processes are
// not tied to it. The context still carries ctx's values.
func vmmContext(ctx context.Context) context.Context {
	if OutlivesDaemon() {
		return context.WithoutCancel(ctx)
	}
	return ctx
}
