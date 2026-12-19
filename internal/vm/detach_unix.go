//go:build linux || (darwin && arm64)

package vm

import (
	"os/exec"
	"syscall"
)

// detachVMM puts a VM's Spark process in a process group of its own when VMs
// outlive the daemon. launchd ends the whole process group of a job once its
// main process exits, whether it shut down or was killed, and a terminal's
// Ctrl-C reaches the whole foreground group: in the daemon's group, Spark
// would end with it.
func detachVMM(cmd *exec.Cmd) {
	if !VMMsOutliveDaemon() {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}
