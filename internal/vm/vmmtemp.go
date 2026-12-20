//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// vmmTempDirName is the directory under a configured runtime directory that
// a VM's Spark process gets as its TMPDIR.
const vmmTempDirName = "spark"

// vmmTempDir returns the TMPDIR of a VM's Spark process, or "" when it
// inherits the daemon's. Spark stages a VM in a workspace under its TMPDIR
// ("spark-<pid>-<hex>": its configuration, the private copies of its
// drives, and the files a snapshot is captured into) and keeps it for the
// VM's whole life. When VMs outlive the daemon through a configured runtime
// directory (a systemd service), the daemon's TMPDIR is the service's
// private /tmp, which systemd removes when the daemon stops: a VM taken
// over by the next daemon would run on without its workspace, and every
// snapshot of it would fail. Its workspace is then in <runtime-dir>/spark,
// which outlives the daemon with the VM and is just as private (0700, this
// user's). Without a configured runtime directory the daemon's TMPDIR
// already outlives it (macOS) or the VMs end with the daemon: nothing
// changes.
func vmmTempDir() (string, error) {
	runtimeDir.mu.Lock()
	configured := runtimeDir.configured
	runtimeDir.mu.Unlock()
	if !configured {
		return "", nil
	}
	base, err := vmRuntimeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, vmmTempDirName)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("make the temp dir for Spark: %w", err)
	}
	if err := checkPrivateDir(dir); err != nil {
		return "", fmt.Errorf("the temp dir for Spark cannot be used: %w", err)
	}
	return dir, nil
}

// vmmTempDirs returns the directories where the Spark processes of VMs may
// have their workspaces: the daemon's temp dir, where a daemon without a
// configured runtime directory (or one before v0.1.4) put them, and
// <runtime-dir>/spark when one is configured. Naming them makes nothing.
func vmmTempDirs() []string {
	dirs := []string{os.TempDir()}
	runtimeDir.mu.Lock()
	configured, dir := runtimeDir.configured, runtimeDir.path
	runtimeDir.mu.Unlock()
	if configured && dir != "" {
		dirs = append(dirs, filepath.Join(dir, vmmTempDirName))
	}
	return dirs
}

// setVMMTempDir gives cmd, a VM's Spark process, the TMPDIR of vmmTempDir.
func setVMMTempDir(cmd *exec.Cmd) error {
	dir, err := vmmTempDir()
	if err != nil || dir == "" {
		return err
	}
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = withTempDir(env, dir)
	return nil
}

// withTempDir returns env with its temporary directory variables replaced by
// dir.
func withTempDir(env []string, dir string) []string {
	out := make([]string, 0, len(env)+3)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "TMPDIR", "TMP", "TEMP":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "TMPDIR="+dir, "TMP="+dir, "TEMP="+dir)
}
