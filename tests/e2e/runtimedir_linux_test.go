//go:build e2e && linux

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestVMOutlivesTheServiceDaemon is the daemon of the systemd service
// install.sh writes: it runs with --runtime-dir, and every start of it gets
// a private /tmp of its own that goes with it (PrivateTmp=yes). A VM on a
// network, with a published port and --rm, keeps running while the daemon is
// stopped and started again, and while it is killed, and the next daemon
// takes it over each time: same boot, the published port and its console
// still work, and stopping it removes it and leaves no VMM behind.
func TestVMOutlivesTheServiceDaemon(t *testing.T) {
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
	e := newEnv(t, withDaemonFlags("--runtime-dir", runDir), withDaemonEnv(privateTmp()))
	fi, err := os.Stat(runDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "the runtime dir must be closed to other users")

	e.buildProbe()
	netName, _ := e.network()
	g := e.startGuest(guestOpts{name: "keep", network: netName, env: []string{"PROBE_MARKER=keep"}, args: []string{"--rm"}})
	e.waitLog(g.id, "PROBE_READY", time.Minute)
	stateLine := regexp.MustCompile(`State\s+running`)

	for _, round := range []struct {
		name string
		end  func()
	}{{"stopped", e.stopDaemon}, {"killed", e.killDaemon}} {
		old := e.daemonEnv[len(e.daemonEnv)-1]
		round.end()
		// systemd removes the private /tmp of the daemon that ended.
		require.NoError(t, os.RemoveAll(strings.TrimPrefix(old, "TMPDIR=")))
		e.daemonEnv = append(e.daemonEnv, privateTmp())
		e.startDaemon()

		require.Equalf(t, "running", e.vmState(g.id), "the VM was not taken over after the daemon was %s", round.name)
		requireNoOrphans(e, g.id)
		st := g.status()
		require.Equalf(t, "keep", st.Marker, "after the daemon was %s", round.name)
		require.Equalf(t, 1, st.Boots, "the guest was rebooted after the daemon was %s", round.name)
		require.Contains(t, e.logs(g.id), "took over this running VM")
		require.Regexp(t, stateLine, e.ok("stats", g.id))
	}

	// Printed by the guest after the takeovers: followed by the last daemon.
	e.ok("exec", g.id, "--signal", "SIGHUP")
	e.waitLog(g.id, "PROBE_SIGNAL 1", time.Minute)

	e.ok("stop", g.id)
	e.waitGone(g.id, 60*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)
	left, err := filepath.Glob(filepath.Join(runDir, "*"+g.id+"*"))
	require.NoError(t, err)
	require.Empty(t, left, "the files of a removed VM must leave the runtime dir")
	e.requireHealthy()
}
