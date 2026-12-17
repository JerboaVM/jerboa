//go:build darwin && cgo

package vm

import (
	"errors"
	"fmt"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeMemoryWatchdogKillsOnlyItsProcess(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	v := &VM{ID: "watchdog-test", State: StateRunning, Cfg: Config{MemoryMax: 1}, proc: &osProcess{cmd.Process}}
	require.NoError(t, defaultApplyLimits(v, cmd.Process.Pid))
	t.Cleanup(func() { _ = v.cgroupMgr.Remove() })
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("watchdog did not stop process")
	}
	require.Contains(t, v.Warnings()[0], "overshoot")
}
func TestNativeCPUWeightMapsToOSPriority(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	// The child starts at the test's own nice value, which a shell that
	// nices background jobs raises.
	base, err := syscall.Getpriority(syscall.PRIO_PROCESS, cmd.Process.Pid)
	require.NoError(t, err)
	v := &VM{ID: "priority-test", Cfg: Config{CPUShares: 100}}
	require.NoError(t, defaultApplyLimits(v, cmd.Process.Pid))
	nice, err := syscall.Getpriority(syscall.PRIO_PROCESS, cmd.Process.Pid)
	require.NoError(t, err)
	require.Equal(t, nativeNice(100, base), nice)
}

// The whole 1-10000 range maps onto nice values an unprivileged process may
// set: never below the VMM's own nice value (2048 used to ask for nice 3 from a
// daemon at nice 5 and fail with permission denied), never above 19, and in
// the order of the weights.
func TestNativeNiceStaysWithinWhatAnUnprivilegedProcessMaySet(t *testing.T) {
	cases := []struct {
		weight uint64
		base   int
		want   int
	}{
		{10000, 0, 0}, {100, 0, 10}, {1, 0, 19},
		{10000, 5, 5}, {2048, 5, 7}, {1, 5, 19},
		{10000, 19, 19}, {10000, -3, -3}, {1, -3, 19}, {100, -20, 0},
	}
	for _, c := range cases {
		require.Equal(t, c.want, nativeNice(c.weight, c.base), "weight %d base %d", c.weight, c.base)
	}
	for _, base := range []int{-20, -3, 0, 5, 10, 18} {
		prev := 20
		for w := uint64(1); w <= 10000; w++ {
			n := nativeNice(w, base)
			require.GreaterOrEqual(t, n, base, "weight %d base %d", w, base)
			require.LessOrEqual(t, n, 19)
			require.LessOrEqual(t, n, prev, "weight %d base %d", w, base)
			prev = n
		}
	}
}

// A VMM that already runs niced (a daemon started from a shell that nices
// background jobs) takes every weight without privileges.
func TestNativeCPUWeightFromANicedProcess(t *testing.T) {
	for _, w := range []uint64{10000, 9999, 5000, 2048} {
		cmd := exec.Command("/bin/sleep", "30")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		own, err := syscall.Getpriority(syscall.PRIO_PROCESS, cmd.Process.Pid)
		require.NoError(t, err)
		// The runner may start the test with a negative nice; the case under
		// test is a VMM that runs niced, so base is always above zero.
		base := min(max(own, 0)+5, 18)
		require.NoError(t, syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, base))
		v := &VM{ID: "priority-test", Cfg: Config{CPUShares: w}}
		require.NoError(t, defaultApplyLimits(v, cmd.Process.Pid), "weight %d", w)
		nice, err := syscall.Getpriority(syscall.PRIO_PROCESS, cmd.Process.Pid)
		require.NoError(t, err)
		require.Equal(t, nativeNice(w, base), nice, "weight %d", w)
		require.Contains(t, v.Warnings()[0], fmt.Sprintf("to nice %d;", nice), "weight %d", w)
		require.Contains(t, v.Warnings()[0], fmt.Sprintf("the daemon runs at nice %d", base), "weight %d", w)
	}
}

// The guest's memory is in the VMM, a child of the supervisor the daemon
// started: the watchdog must count it, not only the supervisor's own few MiB.
func TestNativeMemoryWatchdogCountsTheVMMChild(t *testing.T) {
	const supervisor, vmm = 1000, 1001
	var guestMiB atomic.Int64
	guestMiB.Store(20)
	usage := func(pid int) (hostUsage, error) {
		switch pid {
		case supervisor:
			return hostUsage{pid: supervisor, ppid: 1, start: 10, rss: 2 << 20}, nil
		case vmm:
			return hostUsage{pid: vmm, ppid: supervisor, start: 11, rss: guestMiB.Load() << 20}, nil
		}
		return hostUsage{}, errors.New("no such process")
	}
	children := func(pid int) ([]int, error) {
		if pid == supervisor {
			return []int{vmm}, nil
		}
		return nil, nil
	}
	oldUsage, oldChildren := hostUsageReader, hostChildrenReader
	hostUsageReader, hostChildrenReader = usage, children
	t.Cleanup(func() { hostUsageReader, hostChildrenReader = oldUsage, oldChildren })

	proc := &recordingProcess{}
	v := &VM{ID: "tree-watchdog", State: StateRunning, Cfg: Config{MemoryMax: 150 << 20}, proc: proc}
	tree := &treeStats{pid: supervisor, vm: v, tree: true, rootStart: 10}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() { watchMemory(v, tree, done, time.Millisecond); close(finished) }()

	time.Sleep(50 * time.Millisecond)
	require.False(t, proc.killed, "22 MiB in all is under the 150 MiB limit")
	guestMiB.Store(300)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		close(done)
		t.Fatal("the watchdog did not see the VMM's 300 MiB")
	}
	require.True(t, proc.killed)
	require.Contains(t, v.Warnings()[len(v.Warnings())-1], "exceeded")
}
