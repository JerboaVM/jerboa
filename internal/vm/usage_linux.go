//go:build linux

package vm

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

const hostStatsSource = "procfs"

// userHZ is the unit of the times in /proc/<pid>/stat: USER_HZ, which the
// kernel fixes at 100 for user space on every architecture.
const userHZ = 100

var (
	bootTimeOnce sync.Once
	bootTimeSec  uint64
	bootTimeErr  error
)

// bootTime returns when the host booted, in seconds since the epoch (the
// btime line of /proc/stat): process start times are counted from it.
func bootTime() (uint64, error) {
	bootTimeOnce.Do(func() {
		data, err := os.ReadFile("/proc/stat")
		if err != nil {
			bootTimeErr = fmt.Errorf("read /proc/stat: %w", err)
			return
		}
		for _, line := range strings.Split(string(data), "\n") {
			if v, ok := strings.CutPrefix(line, "btime "); ok {
				bootTimeSec, bootTimeErr = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
				return
			}
		}
		bootTimeErr = fmt.Errorf("/proc/stat has no btime")
	})
	return bootTimeSec, bootTimeErr
}

// procStatFields returns the fields of /proc/<pid>/stat after the command,
// which is in parentheses and may itself hold spaces and parentheses:
// fields[0] is the state (field 3 of proc(5)).
func procStatFields(data []byte) ([]string, error) {
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return nil, fmt.Errorf("unexpected /proc stat format")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 22 {
		return nil, fmt.Errorf("unexpected /proc stat format: %d fields", len(fields))
	}
	return fields, nil
}

// readHostUsage samples one process from /proc: CPU time, start time,
// resident memory and bytes read and written.
func readHostUsage(pid int) (hostUsage, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return hostUsage{}, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	return parseProcStat(pid, data)
}

func parseProcStat(pid int, data []byte) (hostUsage, error) {
	f, err := procStatFields(data)
	if err != nil {
		return hostUsage{}, fmt.Errorf("pid %d: %w", pid, err)
	}
	// Indexes are proc(5) field numbers minus 3.
	ppid, err1 := strconv.Atoi(f[1])
	utime, err2 := strconv.ParseUint(f[11], 10, 64)
	stime, err3 := strconv.ParseUint(f[12], 10, 64)
	started, err4 := strconv.ParseUint(f[19], 10, 64)
	rssPages, err5 := strconv.ParseInt(f[21], 10, 64)
	for _, e := range []error{err1, err2, err3, err4, err5} {
		if e != nil {
			return hostUsage{}, fmt.Errorf("pid %d: parse /proc stat: %w", pid, e)
		}
	}
	boot, err := bootTime()
	if err != nil {
		return hostUsage{}, err
	}
	u := hostUsage{
		pid:   pid,
		ppid:  ppid,
		cpuNS: (utime + stime) * (1_000_000_000 / userHZ),
		start: boot*1_000_000 + started*(1_000_000/userHZ),
		rss:   rssPages * int64(os.Getpagesize()),
	}
	// Another user's process (a confined VMM) may not let the daemon read
	// its I/O: its disk bytes are then not counted, the rest still is.
	if io, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid)); err == nil {
		u.disk = procIOBytes(io)
	}
	return u, nil
}

// procIOBytes adds the bytes /proc/<pid>/io says the process made the
// storage layer read and write.
func procIOBytes(data []byte) int64 {
	var total int64
	for _, line := range strings.Split(string(data), "\n") {
		name, v, ok := strings.Cut(line, ":")
		if !ok || (name != "read_bytes" && name != "write_bytes") {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			total = saturatingAddInt64(total, n)
		}
	}
	return total
}

// listHostChildren returns the children of pid: the children files of its
// threads (any thread may have started one), else, on a kernel without
// them, a scan of /proc for processes whose parent is pid.
func listHostChildren(pid int) ([]int, error) {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil, fmt.Errorf("list threads of %d: %w", pid, err)
	}
	var children []int
	for _, task := range tasks {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/children", pid, task.Name()))
		if os.IsNotExist(err) {
			return scanChildren(pid)
		}
		if err != nil {
			continue // the thread ended
		}
		for _, field := range strings.Fields(string(data)) {
			if n, err := strconv.Atoi(field); err == nil && n > 0 {
				children = append(children, n)
			}
		}
	}
	return children, nil
}

func scanChildren(pid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list /proc: %w", err)
	}
	var children []int
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", n))
		if err != nil {
			continue
		}
		if f, err := procStatFields(data); err == nil && f[1] == strconv.Itoa(pid) {
			children = append(children, n)
		}
	}
	return children, nil
}
