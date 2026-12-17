//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"runtime"
	"time"
)

var newStatsCollector func(pid int, v *VM) StatsCollector

// StatsCollector provides runtime resource usage for a VM process.
type StatsCollector interface {
	Collect() RuntimeStats
}

// NoopStatsCollector returns fallback stats when no collector is available.
type NoopStatsCollector struct {
	ID    string
	State string
}

func (n NoopStatsCollector) Collect() RuntimeStats {
	return RuntimeStats{
		ID:        n.ID,
		State:     n.State,
		Timestamp: time.Now(),
		Source:    "fallback",
	}
}

func numCPU() int {
	return runtime.NumCPU()
}
