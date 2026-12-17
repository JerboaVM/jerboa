//go:build darwin && cgo

package vm

import (
	"errors"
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
	v := &VM{ID: "priority-test", Cfg: Config{CPUShares: 100}}
	require.NoError(t, defaultApplyLimits(v, cmd.Process.Pid))
	nice, err := syscall.Getpriority(syscall.PRIO_PROCESS, cmd.Process.Pid)
	require.NoError(t, err)
	require.Equal(t, nativeNice(100), nice)
	require.Greater(t, nativeNice(1), nativeNice(100))
	require.Greater(t, nativeNice(100), nativeNice(10000))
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
