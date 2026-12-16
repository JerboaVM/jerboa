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

// vmmGrandchild returns the deepest spark --vmm-child under the supervisor
// of VM id: on Linux the VMM in Spark's sandbox, under its relay.
func (e *env) vmmGrandchild(id string) int {
	e.t.Helper()
	var found int
	require.Eventuallyf(e.t, func() bool {
		sup := vmmPIDs(id)
		if len(sup) == 0 {
			return false
		}
		found = deepestVMMChild(sup[0])
		return found != 0
	}, 30*time.Second, 100*time.Millisecond, "VM %s has no spark --vmm-child below its supervisor", id)
	return found
}

func deepestVMMChild(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
	if err != nil {
		return 0
	}
	for _, f := range strings.Fields(string(data)) {
		child, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		if deeper := deepestVMMChild(child); deeper != 0 {
			return deeper
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", child))
		if strings.Contains(string(cmdline), "--vmm-child") {
			return child
		}
	}
	return 0
}

// TestVMMDeathWithoutNetworkIsNoticed kills the VMM of a VM without a
// network, which leaves Spark's relay process running: the daemon must still
// see the VM end, `run --attach` must exit with a failure, and --restart
// on-failure must bring the VM back under its ID.
func TestVMMDeathWithoutNetworkIsNoticed(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()

	t.Run("attached", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		cmd := e.command(ctx, "run", "probe", "--network", "none", "--attach", "--name", "attached-none")
		var out syncBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		require.NoError(t, cmd.Start())
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		require.Eventually(t, func() bool { return e.vmState("attached-none") == "running" }, time.Minute, 200*time.Millisecond)
		for _, v := range e.ps() {
			if v.Name == "attached-none" {
				e.vmIDs[v.ID] = true
			}
		}
		id := e.psID("attached-none")
		require.NoError(t, killPID(e.vmmGrandchild(id)))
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

	t.Run("restart on failure", func(t *testing.T) {
		id := strings.TrimSpace(e.ok("run", "probe", "--network", "none", "--name", "restart-none", "--restart", "on-failure:2"))
		e.vmIDs[id] = true
		e.waitState(id, "running", time.Minute)
		first := e.vmmGrandchild(id)
		require.NoError(t, killPID(first))
		require.Eventuallyf(t, func() bool {
			pids := vmmPIDs(id)
			return e.vmState(id) == "running" && len(pids) == 1 && deepestVMMChild(pids[0]) != 0 && deepestVMMChild(pids[0]) != first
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
