//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A runtime directory given to the daemon (jerboad --runtime-dir, which the
// systemd unit of install.sh points at /run/jerboa) holds everything a
// running VM needs the next daemon to find: its API socket, console and
// Spark config, and the VM's Spark is not ended when the daemon shuts down.
// It is made private, and made again at the same path when
// something removed it.
func TestSetRuntimeDirHoldsTheFilesOfRunningVMs(t *testing.T) {
	base := isolateRuntimeDir(t)
	dir := filepath.Join(base, "svc")
	require.NoError(t, SetRuntimeDir(dir))

	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())

	const id = "0123456789ab"
	assert.Equal(t, filepath.Join(dir, "fc-"+id+".sock"), nativeFCSocketPath(id))
	assert.Equal(t, filepath.Join(dir, "fc-"+id+"-console.log"), consolePath(id))
	cfgBase, err := fcConfigBase()
	require.NoError(t, err)
	assert.Equal(t, dir, cfgBase, "the Spark config must stay with the VM, not in the daemon's private /tmp")

	require.NoError(t, os.RemoveAll(dir))
	got, err := vmRuntimeDir()
	require.NoError(t, err)
	assert.Equal(t, dir, got, "a removed runtime dir is made again where the VMs' paths point")
}

// Without a configured directory the Spark config stays in the temp dir, as
// before, so macOS and Windows keep their layout.
func TestFCConfigBaseDefaultsToTheTempDir(t *testing.T) {
	base := isolateRuntimeDir(t)
	got, err := fcConfigBase()
	require.NoError(t, err)
	assert.Equal(t, base, filepath.Clean(got))
}

func TestSetRuntimeDirNarrowsAWideMode(t *testing.T) {
	base := isolateRuntimeDir(t)
	dir := filepath.Join(base, "wide")
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, SetRuntimeDir(dir))
	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
}

func TestSetRuntimeDirRefusesWhatIsNotAPrivateDirectory(t *testing.T) {
	base := isolateRuntimeDir(t)
	target := filepath.Join(base, "target")
	require.NoError(t, os.Mkdir(target, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(target, link))
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	for _, dir := range []string{"relative/dir", link, file} {
		require.Error(t, SetRuntimeDir(dir), dir)
	}
	runtimeDir.mu.Lock()
	defer runtimeDir.mu.Unlock()
	assert.False(t, runtimeDir.configured)
	assert.Empty(t, runtimeDir.path)
}

// A configured runtime dir that someone replaced is refused, never swapped
// for another: the VMs that keep running look for their sockets there, and
// so does the next daemon.
func TestConfiguredRuntimeDirIsNeverReplaced(t *testing.T) {
	base := isolateRuntimeDir(t)
	dir := filepath.Join(base, "svc")
	require.NoError(t, SetRuntimeDir(dir))
	require.NoError(t, os.Remove(dir))
	elsewhere := filepath.Join(base, "elsewhere")
	require.NoError(t, os.Mkdir(elsewhere, 0o700))
	require.NoError(t, os.Symlink(elsewhere, dir))

	_, err := vmRuntimeDir()
	require.Error(t, err)
	assert.Equal(t, dir, runtimeDirPath())
	_, err = fcConfigBase()
	require.Error(t, err)
}

// A VM's Spark config directory is found in the configured runtime dir and
// in the temp dir, where a daemon without one (an earlier version) made it,
// and removed from both once the VM is known to be dead, with its console
// and the sockets of its network link, which would otherwise stay in a
// runtime dir that outlives the daemon.
func TestRemoveVMRuntimeFilesFindsConfigsInBothPlaces(t *testing.T) {
	base := isolateRuntimeDir(t)
	dir := filepath.Join(base, "svc")
	require.NoError(t, SetRuntimeDir(dir))
	const id = "0123456789ab"
	inRuntime, err := os.MkdirTemp(dir, "jerboa-fc-"+id+"-")
	require.NoError(t, err)
	inTemp, err := os.MkdirTemp(base, "jerboa-fc-"+id+"-")
	require.NoError(t, err)
	other, err := os.MkdirTemp(dir, "jerboa-fc-ba9876543210-")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{inRuntime, inTemp}, fcConfigDirs(id))
	var left []string
	for _, name := range []string{"net-" + id + ".sock", "net-" + id + ".ctl", "fc-" + id + "-console.log"} {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, nil, 0o600))
		left = append(left, p)
	}
	removeVMRuntimeFiles(id)
	for _, p := range left {
		assert.NoFileExists(t, p)
	}
	assert.NoDirExists(t, inRuntime)
	assert.NoDirExists(t, inTemp)
	assert.DirExists(t, other)
}

// Spark is started with a context the daemon cancels as it shuts down. With
// a runtime directory that outlives the daemon, or on macOS, where the next
// daemon finds the VMs in the same TMPDIR, that must not end the VMs, and
// Spark is in a process group of its own; otherwise they end with the daemon,
// as before.
func TestVMMContextOutlivesTheDaemonOnlyWithARuntimeDir(t *testing.T) {
	base := isolateRuntimeDir(t)
	setOutliveByDefault(t, false)
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	cancel()
	require.Error(t, vmmContext(ctx).Err(), "without a runtime dir the VMs end with the daemon")
	require.False(t, VMMsOutliveDaemon())
	cmd := exec.Command("spark")
	detachVMM(cmd)
	assert.Nil(t, cmd.SysProcAttr, "a VMM that ends with the daemon stays in its process group")

	require.NoError(t, SetRuntimeDir(filepath.Join(base, "svc")))
	got := vmmContext(ctx)
	require.NoError(t, got.Err(), "a daemon shutting down must not end the VMs it leaves to the next one")
	assert.Equal(t, "v", got.Value(key{}))
	require.True(t, VMMsOutliveDaemon())
	detachVMM(cmd)
	require.NotNil(t, cmd.SysProcAttr)
	assert.True(t, cmd.SysProcAttr.Setpgid, "a VMM that outlives the daemon must not be in its process group")
}

// On macOS the VMs outlive the daemon without a runtime directory.
func TestVMMsOutliveTheDaemonByDefaultOnMacOS(t *testing.T) {
	isolateRuntimeDir(t)
	setOutliveByDefault(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, vmmContext(ctx).Err())
	require.True(t, VMMsOutliveDaemon())
}

// Which running VMs a restarting daemon can leave running: none when VMs end
// with the daemon, and on Linux not those with resource limits, whose cgroup
// the service needs back (ReleaseServiceCgroup).
func TestCanOutliveDaemon(t *testing.T) {
	base := isolateRuntimeDir(t)
	setOutliveByDefault(t, false)
	plain := &VM{}
	limited := &VM{Cfg: Config{CPUShares: 512}}
	capped := &VM{Cfg: Config{MemoryMax: 64 << 20}}
	for _, v := range []*VM{plain, limited, capped} {
		assert.False(t, CanOutliveDaemon(v), "VMs end with a daemon without a runtime dir")
	}
	require.NoError(t, SetRuntimeDir(filepath.Join(base, "svc")))
	assert.True(t, CanOutliveDaemon(plain))
	wantLimited := runtime.GOOS != "linux"
	assert.Equal(t, wantLimited, CanOutliveDaemon(limited))
	assert.Equal(t, wantLimited, CanOutliveDaemon(capped))
}

func setOutliveByDefault(t *testing.T, v bool) {
	t.Helper()
	old := vmmsOutliveByDefault
	vmmsOutliveByDefault = v
	t.Cleanup(func() { vmmsOutliveByDefault = old })
}
