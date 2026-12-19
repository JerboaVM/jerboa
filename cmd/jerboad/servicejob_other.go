//go:build (darwin && arm64) || (windows && amd64)

package main

import "context"

// serviceRestarting is only known on Linux, from systemd: elsewhere a
// restart that keeps the VMs asks for it with Daemon.Shutdown.
func serviceRestarting(context.Context) bool { return false }
