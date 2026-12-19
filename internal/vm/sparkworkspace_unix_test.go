//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/vm/vmtest"
)

// shortTempDir points TMPDIR at a new directory with a short path: the
// VMs' sockets may be made under it, and a socket path is limited to about
// a hundred bytes.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jbw")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("TMPDIR", dir)
	// The VMs' runtime dir is chosen under TMPDIR once and kept: this test
	// chooses its own, and the next test gets back the one it had.
	runtimeDir.mu.Lock()
	kept := runtimeDir.path
	runtimeDir.path = ""
	runtimeDir.mu.Unlock()
	t.Cleanup(func() {
		runtimeDir.mu.Lock()
		runtimeDir.path = kept
		runtimeDir.mu.Unlock()
	})
	return dir
}

// deadPID returns the pid of a process that has ended and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", ":") //nolint:noctx // ends at once
	require.NoError(t, cmd.Run())
	require.False(t, processAlive(cmd.Process.Pid))
	return cmd.Process.Pid
}

// sparkWorkspaces lists the spark-* entries of dir.
func sparkWorkspaces(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "spark-*"))
	require.NoError(t, err)
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	return names
}

// Only the workspace of the Spark that ended goes: not that of a live
// process, nor a name that only looks like one, nor a directory others can
// enter, nor a link, nor the workspace of a pid with the same digits first.
func TestRemoveSparkWorkspacesOfAnEndedSupervisorOnly(t *testing.T) {
	tmp := shortTempDir(t)
	dead := deadPID(t)
	mk := func(name string, mode os.FileMode) {
		path := filepath.Join(tmp, name)
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "config.json"), []byte("{}"), 0o600))
		require.NoError(t, os.Chmod(path, mode))
	}
	gone := fmt.Sprintf("spark-%d-0badc0de", dead)
	mk(gone, 0o700)
	kept := []string{
		fmt.Sprintf("spark-%d-0badc0de", os.Getpid()),   // a live process
		fmt.Sprintf("spark-%d1-0badc0de", dead),         // another pid
		fmt.Sprintf("spark-%d-0badc0dg", dead),          // not Spark's name
		fmt.Sprintf("spark-%d-0badc0de0", dead),         // not Spark's name
		fmt.Sprintf("spark-%d-usernet", dead),           // not a workspace
		fmt.Sprintf("spark-%d-deadbeef", dead) + "-old", // not Spark's name
	}
	for _, name := range kept {
		mk(name, 0o700)
	}
	open := fmt.Sprintf("spark-%d-feedface", dead)
	mk(open, 0o755) // not a private workspace
	kept = append(kept, open)
	target := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.Mkdir(target, 0o700))
	link := fmt.Sprintf("spark-%d-cafebabe", dead)
	require.NoError(t, os.Symlink(target, filepath.Join(tmp, link)))
	kept = append(kept, link)

	removeSparkWorkspaces(dead)
	assert.NoDirExists(t, filepath.Join(tmp, gone))
	assert.ElementsMatch(t, kept, sparkWorkspaces(t, tmp))
	assert.DirExists(t, target)

	removeSparkWorkspaces(0)
	removeSparkWorkspaces(-1)
	assert.ElementsMatch(t, kept, sparkWorkspaces(t, tmp))
}

// L22: a VM stopped with --force kills its Spark supervisor, which cannot
// remove its workspace; it stayed in the daemon's TMPDIR until the next
// Spark started. The daemon removes it once it has reaped the supervisor.
func TestFaults_ForcedStopRemovesTheSupervisorsWorkspace(t *testing.T) {
	tmp := shortTempDir(t)
	t.Setenv(vmtest.WorkspaceEnv, "1")
	mgr := newFakeSparkManager(t, fakeVMM("ignore-term"))
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	waitReady(t, v)
	require.Len(t, sparkWorkspaces(t, tmp), 1, "the supervisor staged no workspace")

	require.NoError(t, mgr.Kill(context.Background(), v.ID))
	waitDone(t, v)
	assert.Empty(t, sparkWorkspaces(t, tmp), "a killed supervisor's workspace is left behind")
	require.NoError(t, mgr.Remove(context.Background(), v.ID))
}

// The same for a VM a restarted daemon took over, whose supervisor is then
// killed: the adopt monitor sees it gone and removes its workspace.
func TestFaults_AdoptedSupervisorKilledLeavesNoWorkspace(t *testing.T) {
	tmp := shortTempDir(t)
	store := NewMemoryStore()
	v, err := store.Create(Config{Name: "app", ImagePath: "a.img"})
	require.NoError(t, err)
	pid, _ := survivingHypervisor(t, v.ID)
	work := filepath.Join(tmp, fmt.Sprintf("spark-%d-0badc0de", pid))
	require.NoError(t, os.Mkdir(work, 0o700))
	v.mu.Lock()
	v.State = StateRunning
	v.mu.Unlock()
	require.False(t, recoverVM(store, v, pid))
	assert.DirExists(t, work, "the workspace of a running supervisor was removed")

	killPID(pid)
	waitDone(t, v)
	assert.NoDirExists(t, work)
}
