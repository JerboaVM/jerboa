package main

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"
)

// serviceRestarting reports whether systemd is restarting the service this
// daemon runs as (systemctl restart, try-restart, reload-or-restart, and the
// restart install.sh makes after an upgrade), rather than stopping it
// (systemctl stop, disable --now, the host shutting down). systemd sends the
// same SIGTERM for both; the job it runs for the unit tells them apart.
// Anything it cannot find out (not a service, no systemctl) is a stop, which
// stops the VMs: leaving them running is only done when asked for.
func serviceRestarting(ctx context.Context) bool {
	unit := serviceUnit(readFile("/proc/self/cgroup"))
	if unit == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := listJobs(ctx)
	if err != nil {
		slog.Warn("jerboad: cannot tell a restart of the service from a stop; stopping the VMs", "unit", unit, "err", err)
		return false
	}
	return restartQueued(out, unit)
}

// listJobs runs systemctl list-jobs; tests replace it.
var listJobs = func(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "systemctl", "list-jobs", "--no-legend", "--plain", "--no-pager").Output() //nolint:wrapcheck // the caller logs it
}

// readFile is os.ReadFile without the error; tests replace it.
var readFile = func(path string) []byte {
	data, _ := os.ReadFile(path) //nolint:gosec // fixed procfs path
	return data
}

// serviceUnit is the systemd service whose cgroup /proc/self/cgroup names:
// the last .service element of the path, so that the daemon's leaf
// (jerboad.service/daemon, DelegateSubgroup=) still names its service.
func serviceUnit(cgroup []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(cgroup))
	for sc.Scan() {
		// cgroup v2: "0::/system.slice/jerboad.service/daemon".
		path, ok := strings.CutPrefix(sc.Text(), "0::")
		if !ok {
			continue
		}
		parts := strings.Split(path, "/")
		for i := len(parts) - 1; i >= 0; i-- {
			if strings.HasSuffix(parts[i], ".service") {
				return parts[i]
			}
		}
	}
	return ""
}

// restartQueued reports whether systemctl list-jobs output (JOB UNIT TYPE
// STATE) has a restart job for unit. A restart runs as a "restart" job until
// the unit has stopped, and becomes a start job only then.
func restartQueued(listJobs []byte, unit string) bool {
	sc := bufio.NewScanner(bytes.NewReader(listJobs))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 3 && f[1] == unit && (f[2] == "restart" || f[2] == "try-restart") {
			return true
		}
	}
	return false
}
