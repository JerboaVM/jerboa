//go:build e2e && (linux || darwin)

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// TestDaemonExitKeepsOrStopsVMs is what happens to running VMs when the
// daemon exits. A daemon that is replaced (jerboa daemon restart, systemctl
// restart, an upgrade: Daemon.Shutdown with keep_vms) or that is killed (a
// crash, the OOM killer) leaves them running, and the next daemon takes them
// over: same boot, the published port and console still work. A daemon that
// stops (jerboa daemon stop, systemctl stop, a SIGTERM) stops them in order
// first, as jerboa stop does: --rm removes the one run with it, and no VMM is
// left behind.
//
// On Linux the daemon runs as the systemd service of install.sh does: with
// --runtime-dir, and a private /tmp of its own on every start that goes with
// it (PrivateTmp=yes). On macOS the VMs are in the runtime directory under
// the daemon's TMPDIR, which launchd gives the next daemon too.
func TestDaemonExitKeepsOrStopsVMs(t *testing.T) {
	base, err := os.MkdirTemp(tempRoot(), "jb-rd-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	runDir := filepath.Join(base, "run")
	starts := 0
	privateTmp := func() string {
		starts++
		dir := filepath.Join(base, fmt.Sprintf("tmp%d", starts))
		require.NoError(t, os.Mkdir(dir, 0o700))
		return "TMPDIR=" + dir
	}
	linux := runtime.GOOS == "linux"
	var opts []envOption
	if linux {
		opts = append(opts, withDaemonFlags("--runtime-dir", runDir), withDaemonEnv(privateTmp()))
	}
	e := newEnv(t, opts...)
	if linux {
		fi, err := os.Stat(runDir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "the runtime dir must be closed to other users")
	}

	e.buildProbe()
	netName, _ := e.network()
	g := e.startGuest(guestOpts{name: "keep", network: netName, env: []string{"PROBE_MARKER=keep"}, args: []string{"--rm"}})
	other := e.startGuest(guestOpts{name: "other", network: netName, env: []string{"PROBE_MARKER=other"}})
	e.waitLog(g.id, "PROBE_READY", time.Minute)
	stateLine := regexp.MustCompile(`State\s+running`)

	for _, round := range []struct {
		name string
		end  func()
	}{{"restarted", e.shutdownKeepingVMs}, {"killed", e.killDaemon}} {
		if linux {
			old := e.daemonEnv[len(e.daemonEnv)-1]
			round.end()
			// systemd removes the private /tmp of the daemon that ended.
			require.NoError(t, os.RemoveAll(strings.TrimPrefix(old, "TMPDIR=")))
			e.daemonEnv = append(e.daemonEnv, privateTmp())
		} else {
			round.end()
		}
		require.NotEmptyf(t, vmmPIDs(g.id), "the VMM ended with the daemon that was %s", round.name)
		e.startDaemon()

		for _, v := range []*guest{g, other} {
			require.Equalf(t, "running", e.vmState(v.id), "the VM was not taken over after the daemon was %s", round.name)
		}
		requireNoOrphans(e, g.id, other.id)
		st := g.status()
		require.Equalf(t, "keep", st.Marker, "after the daemon was %s", round.name)
		require.Equalf(t, 1, st.Boots, "the guest was rebooted after the daemon was %s", round.name)
		require.Contains(t, e.logs(g.id), "took over this running VM")
		require.Regexp(t, stateLine, e.ok("stats", g.id))
	}

	// Printed by the guest after the takeovers: followed by the last daemon.
	e.ok("exec", g.id, "--signal", "SIGHUP")
	e.waitLog(g.id, "PROBE_SIGNAL 1", time.Minute)

	// A VM taken over can be snapshotted: Spark captures it in its working
	// directory, which on Linux must not be in the private /tmp of the
	// daemon that started it (F-A of the v0.1.4 rc1 report).
	if linux {
		work, err := filepath.Glob(filepath.Join(runDir, "spark", "spark-*"))
		require.NoError(t, err)
		require.Len(t, work, 2, "each VM's Spark works in the runtime dir")
	}
	require.Equal(t, "1", other.count())
	res := e.run("snapshot", "create", other.id, "taken-over")
	require.Equalf(t, 0, res.code, "snapshot create of a VM taken over failed:\n%s", res.all())
	require.Equal(t, "running", e.vmState(other.id), "the VM is resumed after the capture")

	// A daemon that stops stops its VMs before it exits.
	e.stopDaemon()
	e.waitNoVMM(g.id, 5*time.Second)
	e.waitNoVMM(other.id, 5*time.Second)
	require.Contains(t, e.daemonLog(), "stopping the running VMs before exiting")
	if linux {
		e.daemonEnv = append(e.daemonEnv, privateTmp())
	}
	e.startDaemon()
	e.waitGone(g.id, 30*time.Second)
	require.Equal(t, "stopped", e.vmState(other.id), "a VM the daemon stopped stays stopped")
	require.NotContains(t, e.logs(other.id), "took over this running VM")

	// The snapshot taken after the takeovers restores.
	res = e.run("snapshot", "restore", other.id, "taken-over")
	require.Equalf(t, 0, res.code, "snapshot restore failed:\n%s", res.all())
	e.waitState(other.id, "running", 30*time.Second)
	other.waitReady()
	// The snapshot was taken after one request: a restored guest answers
	// the second, a guest that booted again would answer 1.
	require.Equal(t, "2", other.count(), "the restored guest does not go on from the snapshot's memory")
	require.Equal(t, "other", other.status().Marker)
	e.ok("stop", other.id)
	e.waitState(other.id, "stopped", 30*time.Second)
	e.waitNoVMM(other.id, 15*time.Second)
	e.ok("snapshot", "rm", "taken-over")
	if linux {
		left, err := filepath.Glob(filepath.Join(runDir, "*"+g.id+"*"))
		require.NoError(t, err)
		require.Empty(t, left, "the files of a removed VM must leave the runtime dir")
		work, err := filepath.Glob(filepath.Join(runDir, "spark", "spark-*"))
		require.NoError(t, err)
		require.Empty(t, work, "Spark left its working directory behind")
	}
	e.ok("rm", other.id)
	e.requireHealthy()
}

// shutdownKeepingVMs ends the daemon the way jerboa daemon restart does:
// Daemon.Shutdown with keep_vms, then the service manager's SIGTERM.
func (e *env) shutdownKeepingVMs() {
	e.t.Helper()
	require.NotNil(e.t, e.daemon, "no daemon to restart")
	c, err := api.DialWithToken("unix://"+e.sock, "")
	require.NoError(e.t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := c.DaemonInfo(ctx)
	require.NoError(e.t, err)
	require.True(e.t, info.KeepVMs, "a daemon whose VMs outlive it must say so")
	require.NoError(e.t, c.ShutdownKeepingVMs(ctx))
	_ = c.Close()
	e.stopDaemon()
}
