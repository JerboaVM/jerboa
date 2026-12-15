//go:build linux || (darwin && arm64)

package vm

import (
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A live process of this user started with a VM's API socket is recognized
// as its supervisor; the ownership check reads the process's user too.
func TestProcessIsNativeFCSupervisor_LiveProcessOfThisUser(t *testing.T) {
	const id = "0123456789ab"
	cmd := exec.Command("/bin/sh", "-c", "sleep 30; :", "sh", "--api-sock", nativeFCSocketPath(id)) //nolint:noctx // killed below
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	// "; :" keeps the shell from replacing itself with sleep, which would
	// drop the arguments.
	require.Eventually(t, func() bool { return processIsNativeFCSupervisor(cmd.Process.Pid, id) }, 5*time.Second, 20*time.Millisecond)
	require.False(t, processIsNativeFCSupervisor(cmd.Process.Pid, "ffffffffffff"))
	require.Equal(t, cmd.Process.Pid, findNativeFCSupervisor(id))
}
