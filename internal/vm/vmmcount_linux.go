//go:build linux

package vm

import (
	"bytes"
	"fmt"
	"os"
)

// vmmChildCount walks the process tree under pid and counts the processes
// that run the VM: spark --vmm-child (the VMM, and on Linux its relay out of
// the sandbox). The network helper under them (spark usernet) does not count:
// Spark ends it first when a guest exits and then flushes the guest's disks,
// which can take many seconds, so its absence does not mean a dead VM. Spark
// 0.3.1 and newer end the VM themselves when the helper dies. False when the
// tree cannot be read.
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
			if cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", c)); err == nil && isVMMChild(cmdline) {
				n++
			}
		}
	}
	return n, true
}

// isVMMChild reports whether a NUL-separated command line has the argument
// --vmm-child.
func isVMMChild(cmdline []byte) bool {
	for _, arg := range bytes.Split(cmdline, []byte{0}) {
		if string(arg) == "--vmm-child" {
			return true
		}
	}
	return false
}
