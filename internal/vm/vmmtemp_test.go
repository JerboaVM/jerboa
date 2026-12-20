//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/vm/vmtest"
)

// F-A of the v0.1.4 rc1 report: with a configured runtime directory (the
// systemd service of install.sh), a VM's Spark stages its workspace in
// <runtime-dir>/spark, not in the daemon's TMPDIR, the service's private
// /tmp that systemd removes when the daemon stops. A VM taken over by the
// next daemon kept running without its workspace, and every snapshot of it
// failed. The workspace now outlives the daemon's temp dir with the VM, and
// is removed with the VM's Spark (L22).
func TestVMMWorkspaceOutlivesTheDaemonsTempDir(t *testing.T) {
	base := isolateRuntimeDir(t)
	daemonTmp := filepath.Join(base, "privatetmp")
	require.NoError(t, os.Mkdir(daemonTmp, 0o700))
	t.Setenv("TMPDIR", daemonTmp)
	runDir := filepath.Join(base, "run")
	require.NoError(t, SetRuntimeDir(runDir))
	t.Setenv(vmtest.WorkspaceEnv, "1")

	mgr := newFakeSparkManager(t, fakeVMM("ignore-term"))
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	waitReady(t, v)

	sparkTmp := filepath.Join(runDir, "spark")
	fi, err := os.Stat(sparkTmp)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "the VMM temp dir must be closed to other users")
	require.Len(t, sparkWorkspaces(t, sparkTmp), 1, "Spark did not stage the VM under the runtime dir")
	assert.Empty(t, sparkWorkspaces(t, daemonTmp), "Spark staged the VM in the daemon's private /tmp")

	// systemd removes the private /tmp of a daemon that stops.
	require.NoError(t, os.RemoveAll(daemonTmp))
	assert.Len(t, sparkWorkspaces(t, sparkTmp), 1, "the workspace went with the daemon's temp dir")

	// L22: a killed Spark cannot remove its workspace; the daemon does.
	require.NoError(t, mgr.Kill(context.Background(), v.ID))
	waitDone(t, v)
	assert.Empty(t, sparkWorkspaces(t, sparkTmp), "a killed supervisor's workspace is left in the runtime dir")
	require.NoError(t, mgr.Remove(context.Background(), v.ID))
}

// Without a configured runtime directory Spark keeps the daemon's TMPDIR
// (macOS, whose launchd gives the next daemon the same one; Windows; a
// daemon run by hand).
func TestVMMTempDirIsTheDaemonsWithoutARuntimeDir(t *testing.T) {
	base := isolateRuntimeDir(t)
	dir, err := vmmTempDir()
	require.NoError(t, err)
	assert.Empty(t, dir)
	assert.Equal(t, []string{os.TempDir()}, vmmTempDirs())
	assert.NoDirExists(t, filepath.Join(base, "jerboa-run-"+fmt.Sprint(os.Getuid()), "spark"))
}

// A VMM temp dir that is not a private directory of this user is refused:
// the VM does not start rather than stage its drives where others can see
// them.
func TestVMMTempDirRefusesWhatIsNotPrivate(t *testing.T) {
	base := isolateRuntimeDir(t)
	runDir := filepath.Join(base, "run")
	require.NoError(t, SetRuntimeDir(runDir))
	target := filepath.Join(base, "elsewhere")
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Symlink(target, filepath.Join(runDir, "spark")))
	_, err := vmmTempDir()
	require.Error(t, err)
	assertNamesSparksDir(t, err, filepath.Join(runDir, "spark"))

	require.NoError(t, os.Remove(filepath.Join(runDir, "spark")))
	require.NoError(t, os.Mkdir(filepath.Join(runDir, "spark"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(runDir, "spark"), 0o755))
	dir, err := vmmTempDir()
	require.NoError(t, err)
	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "a wide VMM temp dir is narrowed")
}

// v0.1.4: an error about <runtime-dir>/spark said "runtime dir", as if the
// runtime directory itself were wrong. It names Spark's directory.
func TestVMMTempDirErrorsNameSparksDir(t *testing.T) {
	base := isolateRuntimeDir(t)
	runDir := filepath.Join(base, "run")
	require.NoError(t, SetRuntimeDir(runDir))
	spark := filepath.Join(runDir, "spark")
	require.NoError(t, os.WriteFile(spark, nil, 0o600))
	_, err := vmmTempDir()
	require.Error(t, err)
	assertNamesSparksDir(t, err, spark)

	// The check itself names the directory it was given, whatever it is.
	missing := filepath.Join(base, "missing", "spark")
	err = checkPrivateDir(missing)
	require.Error(t, err)
	assert.Contains(t, err.Error(), missing)
	assert.NotContains(t, err.Error(), "runtime dir")
}

func assertNamesSparksDir(t *testing.T, err error, dir string) {
	t.Helper()
	assert.Contains(t, err.Error(), "temp dir for Spark", "the error does not say the directory is Spark's")
	assert.Contains(t, err.Error(), dir)
	assert.NotContains(t, err.Error(), "runtime dir", "the error blames the runtime dir: %v", err)
}

func TestWithTempDirReplacesEveryTempVariable(t *testing.T) {
	got := withTempDir([]string{"PATH=/bin", "TMPDIR=/tmp/a", "tmp=/x", "TEMP=/y", "HOME=/h"}, "/run/j/spark")
	assert.Equal(t, []string{"PATH=/bin", "HOME=/h", "TMPDIR=/run/j/spark", "TMP=/run/j/spark", "TEMP=/run/j/spark"}, got)
}
