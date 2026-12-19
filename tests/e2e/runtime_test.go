//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
// SIGTERM stops the VM, and a stopped VM cannot be signaled. One the program
// does not handle can end it, and the VM; and a stop of a program that does
// not handle SIGTERM is not shown as a failure.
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

	// A passed-on signal the program does not handle takes the Linux
	// default action, and when that ends the program the VM stops with it
	// (docs/cli-reference.md, exec). The probe is a Go program, which
	// SIGQUIT ends.
	quit := e.startGuest(guestOpts{name: "sigquit", network: netName})
	e.ok("exec", quit.id, "--signal", "SIGQUIT")
	e.waitState(quit.id, "stopped", time.Minute)

	// The probe does not handle SIGTERM either, so jerboa stop ends it with
	// status 143. The console says the VM was stopped on request, and
	// `jerboa logs` explains no "unimplemented system call" line the program
	// printed before, as it does for a program that failed (R1 of the
	// v0.1.2 report).
	stopped := e.startGuest(guestOpts{name: "unhandled", network: netName, env: []string{"PROBE_UNIMPLEMENTED=1"}})
	e.waitLog(stopped.id, "unimplemented system call", time.Minute)
	e.ok("stop", stopped.id)
	e.waitState(stopped.id, "stopped", time.Minute)
	res := e.run("logs", stopped.id)
	require.Zero(t, res.code, res.all())
	require.Contains(t, res.stdout, "jk: exit 143", "the probe must end with the stop's SIGTERM")
	require.Contains(t, res.stdout, "[jerboa] stopped on request")
	require.NotContains(t, res.stderr, "hint:", "a stop the user asked for is not a failure of the program")
}

// health returns the health `jerboa ps` reports for ref.
func (e *env) health(ref string) string {
	e.t.Helper()
	var rows []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Health string `json:"health"`
	}
	e.jsonOut(&rows, "ps")
	for _, r := range rows {
		if r.ID == ref || r.Name == ref {
			return r.Health
		}
	}
	return ""
}

// TestHealthChecksAnswerForTheGuest checks that a health check reports what
// the guest does: a published port the guest does not listen on is
// unhealthy (the host side of the port accepts on its own), and an HTTP
// redirect is a healthy answer that is not followed. With the user-mode
// network (no --network) and with a Jerboa network.
func TestHealthChecksAnswerForTheGuest(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	for _, network := range []string{"", netName} {
		closedPort, openPort, redirect := freePort(t), freePort(t), freePort(t)
		run := func(name string, port int, guestPort, check string) string {
			args := []string{"run", "probe", "--name", name, "-p", fmt.Sprintf("127.0.0.1:%d:%s", port, guestPort), "--health-check", check}
			if network != "" {
				args = append(args, "--network", network)
			}
			id := strings.TrimSpace(e.ok(args...))
			e.vmIDs[id] = true
			return id
		}
		suffix := "u"
		if network != "" {
			suffix = "n"
		}
		closed := run("closed-"+suffix, closedPort, "8081", "tcp:8081")
		open := run("open-"+suffix, openPort, "8080", "tcp:8080")
		redir := run("redir-"+suffix, redirect, "8080", "http:8080:/redirect")
		// 10 s between probes, 3 failures to be unhealthy.
		require.Eventually(t, func() bool {
			return e.health(closed) == "unhealthy" && e.health(open) == "healthy" && e.health(redir) == "healthy"
		}, 2*time.Minute, time.Second, "network %q: closed=%s open=%s redirect=%s", network, e.health(closed), e.health(open), e.health(redir))
		for _, id := range []string{closed, open, redir} {
			e.stopAndRemove(id)
		}
	}
}

// TestRestartKeepsTheVMID crashes a guest under --restart on-failure: the
// daemon brings it back as the same VM, under the same ID and name, as a
// container keeps its ID across restarts.
func TestRestartKeepsTheVMID(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	g := e.startGuest(guestOpts{name: "crashy", network: netName, args: []string{"--restart", "on-failure:3"}})
	g.get("/exit?code=3")
	require.Eventually(t, func() bool {
		var info struct {
			RestartCount int `json:"restart_count"`
		}
		res := e.run("inspect", g.id)
		return res.code == 0 && json.Unmarshal([]byte(res.stdout), &info) == nil && info.RestartCount == 1
	}, 2*time.Minute, 300*time.Millisecond, "VM %s was not restarted under its ID", g.id)
	g.waitReady()
	rows := e.ps()
	require.Len(t, rows, 1, "a restart must not leave a second VM: %+v", rows)
	require.Equal(t, g.id, rows[0].ID)
	require.Equal(t, "crashy", rows[0].Name)
	require.Equal(t, "running", rows[0].State)
	require.Contains(t, e.logs(g.id), "PROBE_JOURNAL", "the console of both runs stays under the one ID")
}

// TestStopReturnsWithTheVMStopped: stop --force (of one VM or several), and
// a stop whose guest outlives the grace, return once the VMs are stopped,
// network torn down included, so a rm right after them succeeds. On Linux
// stop --force used to return with the VMs still stopping, and the rm failed
// with "vm is stopping, must be stopped first".
func TestStopReturnsWithTheVMStopped(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	a := e.startGuest(guestOpts{name: "fa", network: netName})
	b := e.startGuest(guestOpts{name: "fb", network: netName})
	e.ok("stop", "--force", a.id, b.id)
	require.Equal(t, "stopped", e.vmState(a.id))
	require.Equal(t, "stopped", e.vmState(b.id))
	e.ok("rm", a.id, b.id)

	c := e.startGuest(guestOpts{name: "fc", network: netName})
	e.ok("stop", "--force", c.id)
	e.ok("rm", c.id)

	// A guest that ignores the polite stop is killed after the grace.
	d := e.startGuest(guestOpts{name: "fd", network: netName, env: []string{"PROBE_IGNORE_TERM=1"}})
	e.ok("stop", d.id)
	require.Equal(t, "stopped", e.vmState(d.id))
	e.ok("rm", d.id)
	require.Empty(t, e.ps())
}
