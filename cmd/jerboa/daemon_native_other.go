//go:build !darwin && !windows

package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

// nativeDaemonCommand explains, on Linux, that jerboa does not start or stop
// the daemon: the installer runs it as a systemd service.
func nativeDaemonCommand(_ *cobra.Command, action string, _ daemonOpts) error {
	return fmt.Errorf("jerboa daemon %s manages the macOS and Windows daemon; on Linux jerboad is a systemd service: "+
		"sudo systemctl %s jerboad (jerboa daemon status reports whether it answers)", action, action)
}
