//go:build linux

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVM_Stats_Fallback(t *testing.T) {
	v := &VM{
		ID:        "test-vm",
		State:     StateRunning,
		Cfg:       Config{ImagePath: "test.img", Memory: "256M"},
		CreatedAt: time.Now(),
		done:      make(chan struct{}),
	}

	stats := v.Stats()
	require.Equal(t, "test-vm", stats.ID)
	require.Equal(t, "running", stats.State)
	require.Equal(t, "fallback", stats.Source)
	require.WithinDuration(t, time.Now(), stats.Timestamp, 2*time.Second)
}

func TestVM_Stats_WithProvider(t *testing.T) {
	v := &VM{
		ID:        "test-vm",
		State:     StateRunning,
		Cfg:       Config{ImagePath: "test.img", Memory: "256M"},
		CreatedAt: time.Now(),
		done:      make(chan struct{}),
	}

	expected := RuntimeStats{
		ID:         "test-vm",
		State:      "running",
		CPUPct:     42.5,
		MemBytes:   1048576,
		NetRxBytes: 500,
		NetTxBytes: 800,
		Timestamp:  time.Now(),
		Source:     "procfs",
	}

	v.SetStatsProvider(func() RuntimeStats {
		return expected
	})

	stats := v.Stats()
	require.InDelta(t, expected.CPUPct, stats.CPUPct, 1e-9)
	require.Equal(t, expected.MemBytes, stats.MemBytes)
	require.Equal(t, expected.NetRxBytes, stats.NetRxBytes)
	require.Equal(t, expected.NetTxBytes, stats.NetTxBytes)
	require.Equal(t, "procfs", stats.Source)
}

func TestProcStatsCollector_FallbackOnNonLinux(t *testing.T) {
	collector := NoopStatsCollector{ID: "vm1", State: "stopped"}
	stats := collector.Collect()
	require.Equal(t, "vm1", stats.ID)
	require.Equal(t, "stopped", stats.State)
	require.Equal(t, "fallback", stats.Source)
	require.InDelta(t, 0.0, stats.CPUPct, 1e-9)
	require.Equal(t, int64(0), stats.MemBytes)
}

// Network counters come from the VM's own port (the F-007 regression: they
// once came from an interface every VM shared), and a VM without a network
// reports none.
func TestStatsCollector_NetworkCountersAreTheVMs(t *testing.T) {
	a := &VM{ID: "a", State: StateRunning}
	a.networkStats = func() (int64, int64) { return 900, 100 }
	b := &VM{ID: "b", State: StateRunning}
	b.networkStats = func() (int64, int64) { return 7, 5 }
	none := &VM{ID: "c", State: StateRunning}

	sa := newTreeStatsCollector(os.Getpid(), a).Collect()
	sb := newTreeStatsCollector(os.Getpid(), b).Collect()
	sn := newTreeStatsCollector(os.Getpid(), none).Collect()
	require.Equal(t, [2]int64{900, 100}, [2]int64{sa.NetRxBytes, sa.NetTxBytes})
	require.Equal(t, [2]int64{7, 5}, [2]int64{sb.NetRxBytes, sb.NetTxBytes})
	require.Zero(t, sn.NetRxBytes)
	require.Zero(t, sn.NetTxBytes)
}

// The VM's memory and CPU are in the VMM, a grandchild of the supervisor the
// daemon started (spark --api-sock, then the intermediate child, then
// spark --vmm-child): the collector counts the whole tree, and an idle tree
// reads near 0% CPU, not the cap.
func TestStatsCollector_LinuxCountsTheVMMGrandchild(t *testing.T) {
	// sh starts sh, which starts a process holding memory, as Spark does.
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh -c 'exec tail -f /dev/null' & wait`)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	s := newTreeStatsCollector(cmd.Process.Pid, &VM{ID: "tree", State: StateRunning}).(*treeStats)
	s.tree = true // the test's root is not a Spark supervisor
	// Wait for the tree to settle: until tail runs and its memory shows. A
	// process reads 0 RSS in /proc from its fork until it has faulted a
	// batch of pages after each exec (the counters are per CPU and /proc
	// reads only their flushed total), so a child seen earlier, between fork
	// and exec, would add nothing yet and the tree would read as the root
	// alone.
	var usages []hostUsage
	require.Eventually(t, func() bool {
		var err error
		usages, err = s.readUsages()
		if err != nil {
			return false
		}
		for _, u := range usages[1:] {
			// The name and the memory from one read: a child read as sh
			// with memory may be tail with none a moment later.
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", u.pid))
			if err != nil {
				continue
			}
			now, err := parseProcStat(u.pid, data)
			if err == nil && strings.Contains(string(data), " (tail) ") && now.rss > 0 {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "the grandchild must be found")
	root := usages[0]
	first := s.Collect()
	require.Greater(t, first.MemBytes, root.rss, "the tree's memory, not only the root's")
	require.Equal(t, "procfs-tree", first.Source)
	time.Sleep(300 * time.Millisecond) // an interval to measure CPU over
	second := s.Collect()
	require.Less(t, second.CPUPct, 50.0, "an idle tree must not read as busy")
}

func TestParseProcStat(t *testing.T) {
	// A command with spaces and parentheses must not shift the fields.
	line := "4242 (spark (vmm) x) S 4241 4242 4242 0 -1 4194560 100 0 0 0 " +
		"250 50 0 0 20 0 3 0 1000 123456789 512 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 1 0 0 0 0 0\n"
	u, err := parseProcStat(4242, []byte(line))
	require.NoError(t, err)
	boot, err := bootTime()
	require.NoError(t, err)
	require.Equal(t, 4241, u.ppid)
	require.Equal(t, uint64(3_000_000_000), u.cpuNS, "300 ticks of USER_HZ are 3 s")
	require.Equal(t, boot*1_000_000+10_000_000, u.start, "1000 ticks after boot")
	require.Equal(t, int64(512*os.Getpagesize()), u.rss)

	_, err = parseProcStat(1, []byte("1 (init) S 0"))
	require.Error(t, err)
	require.Equal(t, int64(30), procIOBytes([]byte("rchar: 99\nread_bytes: 10\nwrite_bytes: 20\nother_bytes: 5\n")))
}
