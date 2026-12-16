//go:build e2e && linux

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// vmmChain returns the relay and the VMM of VM id: the spark --vmm-child
// under its supervisor and the spark --vmm-child under that one. Spark puts
// a relay outside its sandbox whenever the VM is on a Jerboa network.
func (e *env) vmmChain(id string) (relay, vmm int) {
	e.t.Helper()
	require.Eventuallyf(e.t, func() bool {
		sup := vmmPIDs(id)
		if len(sup) == 0 {
			return false
		}
		relay = vmmChildOf(sup[0])
		vmm = vmmChildOf(relay)
		return relay != 0 && vmm != 0
	}, 30*time.Second, 100*time.Millisecond, "VM %s has no relay and VMM below its supervisor", id)
	return relay, vmm
}

// vmmChildOf returns a child of pid started as spark --vmm-child, or 0.
func vmmChildOf(pid int) int { return childWith(pid, "--vmm-child") }

// childWith returns a child of pid whose command line has arg, or 0.
func childWith(pid int, arg string) int {
	if pid == 0 {
		return 0
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
	if err != nil {
		return 0
	}
	for _, f := range strings.Fields(string(data)) {
		child, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", child))
		for _, a := range strings.Split(string(cmdline), "\x00") {
			if a == arg {
				return child
			}
		}
	}
	return 0
}

// killVMMBehindAFrozenRelay kills the VMM of VM id while its relay cannot
// notice (stopped), which is what a relay that outlives its VMM looks like
// to the daemon: the supervisor goes on reporting the guest running.
func (e *env) killVMMBehindAFrozenRelay(id string) {
	e.t.Helper()
	relay, vmm := e.vmmChain(id)
	require.NoError(e.t, freezePID(relay))
	e.t.Cleanup(func() { _ = killPID(relay) }) // if the daemon did not end it
	require.NoError(e.t, killPID(vmm))
}

// TestVMMDeathBehindTheSupervisorIsNoticed kills a VM's VMM where its
// supervisor does not see it: the daemon must still see the VM end,
// `run --attach` must exit with a failure, and --restart on-failure must
// bring the VM back under its ID.
func TestVMMDeathBehindTheSupervisorIsNoticed(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()

	t.Run("attached", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		cmd := e.command(ctx, "run", "probe", "--network", netName, "--attach", "--name", "attached")
		var out syncBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		require.NoError(t, cmd.Start())
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		require.Eventually(t, func() bool { return e.vmState("attached") == "running" }, time.Minute, 200*time.Millisecond)
		id := e.psID("attached")
		e.vmIDs[id] = true
		e.killVMMBehindAFrozenRelay(id)
		select {
		case err := <-done:
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "run --attach must fail when the VMM dies; output:\n%s", out.String())
			require.NotZero(t, exitErr.ExitCode())
		case <-time.After(time.Minute):
			t.Fatalf("run --attach is still waiting a minute after its VMM died; output:\n%s", out.String())
		}
		e.waitState(id, "stopped", 30*time.Second)
		e.waitNoVMM(id, 30*time.Second)
	})

	// The report's case: without a Jerboa network the VM's user-mode network
	// runs in a helper (spark usernet) under the VMM; when it dies, Spark
	// 0.3.0 keeps the VM running with no network and says nothing.
	t.Run("network helper", func(t *testing.T) {
		id := strings.TrimSpace(e.ok("run", "probe", "--network", "none", "--name", "helper"))
		e.vmIDs[id] = true
		e.waitState(id, "running", time.Minute)
		var helper int
		require.Eventually(t, func() bool {
			sup := vmmPIDs(id)
			if len(sup) == 0 {
				return false
			}
			for pid := vmmChildOf(sup[0]); pid != 0 && helper == 0; pid = vmmChildOf(pid) {
				helper = childWith(pid, "usernet")
			}
			return helper != 0
		}, 30*time.Second, 100*time.Millisecond)
		require.NoError(t, killPID(helper))
		e.waitState(id, "stopped", 30*time.Second)
		e.waitNoVMM(id, 30*time.Second)
	})

	t.Run("restart on failure", func(t *testing.T) {
		id := strings.TrimSpace(e.ok("run", "probe", "--network", netName, "--name", "restarted", "--restart", "on-failure:2"))
		e.vmIDs[id] = true
		e.waitState(id, "running", time.Minute)
		first := vmmPIDs(id)
		e.killVMMBehindAFrozenRelay(id)
		require.Eventuallyf(t, func() bool {
			now := vmmPIDs(id)
			return e.vmState(id) == "running" && len(now) == 1 && len(first) == 1 && now[0] != first[0]
		}, 2*time.Minute, 300*time.Millisecond, "the VM was not restarted under its ID %s", id)
	})
}

// psID returns the ID of the VM named name.
func (e *env) psID(name string) string {
	e.t.Helper()
	for _, v := range e.ps() {
		if v.Name == name {
			return v.ID
		}
	}
	e.t.Fatalf("no VM named %s", name)
	return ""
}
