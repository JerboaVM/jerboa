//go:build windows && amd64

package vm

import "os/exec"

// detachVMM does nothing on Windows, where VMs end with the daemon.
func detachVMM(*exec.Cmd) {}
