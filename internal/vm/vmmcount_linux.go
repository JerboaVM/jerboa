//go:build linux

package vm

import (
	"bytes"
	"fmt"
	"os"
)

// vmmChildCount walks the process tree under pid and counts the processes
// that run the VM: spark --vmm-child (the VMM, and on Linux its relay out of
// the sandbox) and the helpers its network needs (spark usernet, spark
// netrelay), whose end leaves the guest cut off while Spark 0.3.0 goes on
// reporting it running. False when the tree cannot be read.
func vmmChildCount(pid int) (int, bool) {
	n := 0
	queue := []int{pid}
	seen := map[int]bool{pid: true}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		children, err := listHostChildren(parent)
		if err != nil {
			if parent == pid {
				return 0, false
			}
			continue // ended while we looked
		}
		for _, c := range children {
			if seen[c] || len(seen) > 4096 {
				continue
			}
			seen[c] = true
			queue = append(queue, c)
			if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", c)); err == nil && isSparkWorker(cmdline) {
				n++
			}
		}
	}
	return n, true
}

// isSparkWorker reports whether a NUL-separated command line is one of the
// processes Spark runs a VM with: --vmm-child anywhere, or the usernet or
// netrelay role as its first argument.
func isSparkWorker(cmdline []byte) bool {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	if len(args) > 1 && (string(args[1]) == "usernet" || string(args[1]) == "netrelay") {
		return true
	}
	for _, arg := range args {
		if string(arg) == "--vmm-child" {
			return true
		}
	}
	return false
}
