package vm

import (
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Darwin has no cgroup v2. Preserve the resource controls using explicit native
// approximations: scheduler niceness and a sampled resident-memory watchdog.
// Neither is a kernel-enforced cgroup boundary; inspect reports that distinction.
type CgroupManager struct {
	done chan struct{}
	once sync.Once
}

func (c *CgroupManager) Remove() error { c.once.Do(func() { close(c.done) }); return nil }
func IsCgroupV2Available() bool        { return false }

// The watchdog stops by itself once the process it samples is gone, and an
// adopted VM has none, so there is nothing to release or restore.
func releaseLimits(*VM)   {}
func restoreLimits([]*VM) {}

// EnterDaemonCgroup does nothing: only Linux limits VMs with cgroups.
func EnterDaemonCgroup() {}

// Limits apply to the running process (defaultApplyLimits): nothing to ready.
func defaultPrepareLimits(*VM, *exec.Cmd) (func(), error) { return func() {}, nil }
func nativeNice(weight uint64) int {
	if weight >= 10000 {
		return 0
	}
	if weight < 1 {
		return 19
	}
	return int(math.Round(19 * (1 - math.Log10(float64(weight))/4)))
}
func defaultApplyLimits(v *VM, pid int) error {
	if v.Cfg.CPUShares > 10000 {
		return fmt.Errorf("CPU weight (--cpu-shares) %d is out of range: want 1-10000", v.Cfg.CPUShares)
	}
	if v.Cfg.CPUShares > 0 {
		nice := nativeNice(v.Cfg.CPUShares)
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice); err != nil {
			return fmt.Errorf("native CPU priority: %w", err)
		}
		v.AddWarning(fmt.Sprintf("macOS maps CPU weight %d to nice %d; scheduler priority is not a proportional cgroup guarantee", v.Cfg.CPUShares, nice))
	}
	if v.Cfg.MemoryMax > 0 {
		// The guest's memory is in the VMM, a descendant of the supervisor
		// pid names (spark --api-sock starts spark --vmm-child): the whole
		// tree is measured, as jerboa stats does, or the watchdog only ever
		// sees the supervisor's few MiB.
		tree := &treeStats{pid: pid, vm: v, tree: true}
		initial, err := hostUsageReader(pid)
		if err != nil {
			return fmt.Errorf("native memory watchdog unavailable: %w", err)
		}
		tree.rootStart = initial.start
		cg := &CgroupManager{done: make(chan struct{})}
		v.mu.Lock()
		v.cgroupMgr = cg
		v.mu.Unlock()
		v.AddWarning("macOS memory-max uses a 100ms resident-memory watchdog; temporary overshoot is possible (not a cgroup hard limit)")
		go watchMemory(v, tree, cg.done, 100*time.Millisecond)
	}
	return nil
}

// watchMemory kills v's VMM once the resident memory of its process tree
// exceeds v.Cfg.MemoryMax. It ends when done closes or the root process is
// gone (its identity no longer matches).
func watchMemory(v *VM, tree *treeStats, done <-chan struct{}, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			usages, err := tree.readUsages()
			if err != nil {
				// Gone, or a child listing that failed this once.
				if root, rerr := hostUsageReader(tree.pid); rerr != nil || root.start != tree.rootStart {
					return
				}
				continue
			}
			var rss int64
			for _, u := range usages {
				rss = saturatingAddInt64(rss, u.rss)
			}
			if rss <= v.Cfg.MemoryMax {
				continue
			}
			v.AddWarning(fmt.Sprintf("memory watchdog stopped VM: resident bytes %d exceeded %d", rss, v.Cfg.MemoryMax))
			slog.Warn("native memory limit exceeded", "vm_id", v.ID, "rss", rss, "limit", v.Cfg.MemoryMax)
			v.mu.RLock()
			proc := v.proc
			v.mu.RUnlock()
			if proc != nil {
				_ = proc.kill()
			}
			return
		}
	}
}
