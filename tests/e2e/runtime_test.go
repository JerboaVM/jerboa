//go:build e2e

package e2e

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// signals returns the signals the probe in g has received, by number.
func (g *guest) signals(t *testing.T) []int {
	t.Helper()
	var got []int
	g.getJSONIn(t, "/signals", &got)
	return got
}

// TestExecSignalReachesTheProgram sends signals with `jerboa exec`: one the
// program handles reaches it and leaves the VM running, numbers are the
// guest's (Linux) on every host, a number that is not a signal is refused,
// SIGTERM stops the VM, and a stopped VM cannot be signaled.
func TestExecSignalReachesTheProgram(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	g := e.startGuest(guestOpts{name: "sig", network: netName})

	e.ok("exec", g.id, "--signal", "SIGHUP")
	// 12 is SIGUSR2 in the guest, also where the host calls it something else.
	e.ok("exec", g.id, "--signal", "12")
	var got []int
	require.Eventually(t, func() bool {
		got = g.signals(t)
		return slices.Equal(got, []int{1, 12})
	}, 30*time.Second, 200*time.Millisecond, "the program must receive SIGHUP then SIGUSR2; got %v", got)
	require.Equal(t, "running", e.vmState(g.id), "a passed-on signal must not stop the VM")

	for _, bad := range []string{"0", "-5", "99", "999", "SIGNOPE"} {
		out := e.fails("exec", g.id, "--signal", bad)
		require.Contains(t, out, "signal", bad)
	}
	require.Equal(t, "running", e.vmState(g.id), "a refused signal must leave the VM alone")

	e.ok("exec", g.id, "--signal", "SIGTERM")
	e.waitState(g.id, "stopped", time.Minute)
	out := e.fails("exec", g.id, "--signal", "SIGHUP")
	require.Contains(t, out, "not running")
}
