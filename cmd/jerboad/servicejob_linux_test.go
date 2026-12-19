package main

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The service is found in the daemon's cgroup, also in the leaf
// DelegateSubgroup= puts it in, whatever the unit is called.
func TestServiceUnit(t *testing.T) {
	for cgroup, want := range map[string]string{
		"0::/system.slice/jerboad.service/daemon\n":         "jerboad.service",
		"0::/system.slice/jerboad.service\n":                "jerboad.service",
		"0::/system.slice/jfix014l.service/daemon\n":        "jfix014l.service",
		"0::/user.slice/user-1000.slice/session-3.scope\n":  "",
		"12:pids:/system.slice/x.service\n0::/init.scope\n": "",
		"": "",
		"0::/system.slice/jerboad.service/daemon/vm-abc\n":     "jerboad.service",
		"0::/system.slice/jerboad.service/.control\n":          "jerboad.service",
		"1:name=systemd:/system.slice/jerboad.service\n0::/\n": "",
	} {
		assert.Equalf(t, want, serviceUnit([]byte(cgroup)), "cgroup %q", cgroup)
	}
}

// systemctl list-jobs during systemctl restart, and during systemctl stop,
// as systemd 259 prints them.
func TestRestartQueued(t *testing.T) {
	restart := []byte("533718 jerboad.service restart running\n")
	stop := []byte("533862 jerboad.service stop running\n")
	other := []byte("1 other.service restart running\n2 shutdown.target start waiting\n3 jerboad.service stop running\n")
	assert.True(t, restartQueued(restart, "jerboad.service"))
	assert.False(t, restartQueued(stop, "jerboad.service"))
	assert.False(t, restartQueued(other, "jerboad.service"), "a restart of another unit is not ours")
	assert.False(t, restartQueued(nil, "jerboad.service"))
}

// The decision as the daemon makes it: a restart only when systemd says so,
// and a stop (the VMs are stopped) whenever it cannot tell.
func TestServiceRestarting(t *testing.T) {
	oldRead, oldList := readFile, listJobs
	t.Cleanup(func() { readFile, listJobs = oldRead, oldList })
	inService := func(string) []byte { return []byte("0::/system.slice/jerboad.service/daemon\n") }
	jobs := func(out string, err error) func(context.Context) ([]byte, error) {
		return func(context.Context) ([]byte, error) { return []byte(out), err }
	}
	ctx := context.Background()

	readFile, listJobs = inService, jobs("7 jerboad.service restart running\n", nil)
	assert.True(t, serviceRestarting(ctx), "systemctl restart")
	readFile, listJobs = inService, jobs("7 jerboad.service stop running\n", nil)
	assert.False(t, serviceRestarting(ctx), "systemctl stop")
	readFile, listJobs = inService, jobs("", nil)
	assert.False(t, serviceRestarting(ctx), "a SIGTERM from kill(1): no job")
	readFile, listJobs = inService, jobs("", errors.New("no bus"))
	assert.False(t, serviceRestarting(ctx), "systemd cannot be asked")
	called := false
	readFile = func(string) []byte { return []byte("0::/user.slice/user-1000.slice/session-3.scope\n") }
	listJobs = func(context.Context) ([]byte, error) { called = true; return nil, nil }
	assert.False(t, serviceRestarting(ctx), "not a service")
	assert.False(t, called, "systemd is not asked about a daemon that is not a service")
}
