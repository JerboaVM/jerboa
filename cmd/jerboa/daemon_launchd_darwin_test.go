package main

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// fakeLaunchd simulates what launchd does with one service: bootout only
// sends the job SIGTERM and returns, and the job stays registered (print
// answers, a second bootout fails with ESRCH, bootstrap fails) until it has
// exited, here after exitPolls more prints.
type fakeLaunchd struct {
	service    string
	registered bool
	exiting    bool
	exitPolls  int
	left       int
	calls      []string
}

func (f *fakeLaunchd) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args[0])
	switch args[0] {
	case "print":
		if !f.registered {
			return []byte("Could not find service"), errors.New("exit status 113")
		}
		if f.exiting {
			if f.left == 0 {
				f.registered, f.exiting = false, false
			} else {
				f.left--
			}
		}
		return []byte("state = active"), nil
	case "bootout":
		switch {
		case !f.registered:
			return []byte("Boot-out failed: 113: Could not find specified service"), errors.New("exit status 113")
		case f.exiting:
			return []byte("Boot-out failed: 3: No such process"), errors.New("exit status 3")
		}
		f.exiting, f.left = true, f.exitPolls
		return nil, nil
	case "bootstrap":
		if f.registered {
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		f.registered = true
		return nil, nil
	}
	return nil, errors.New("unexpected launchctl " + args[0])
}

func useFakeLaunchd(t *testing.T, f *fakeLaunchd) {
	t.Helper()
	prev, prevTimeout, prevPoll := launchctl, serviceGoneTimeout, serviceGonePoll
	launchctl = f.run
	serviceGoneTimeout, serviceGonePoll = time.Second, time.Millisecond
	t.Cleanup(func() { launchctl, serviceGoneTimeout, serviceGonePoll = prev, prevTimeout, prevPoll })
}

// TestNativeRestartWaitsForTheStoppedJob is F1 of v0.1.3: restart stops the
// service and then replaces whatever is still registered before bootstrap. A
// job that launchd has only SIGTERMed is still registered, so the second
// bootout failed with "No such process" and restart left the daemon stopped.
func TestNativeRestartWaitsForTheStoppedJob(t *testing.T) {
	for _, polls := range []int{0, 1, 3, 20} {
		f := &fakeLaunchd{service: "gui/1/x", registered: true, exitPolls: polls}
		useFakeLaunchd(t, f)
		ctx := context.Background()
		// stop half of restart
		require.NoError(t, bootoutService(ctx, f.service))
		require.False(t, f.registered, "stop must return once launchd has forgotten the job")
		// start half of restart
		require.NoError(t, bootoutService(ctx, f.service))
		_, err := launchctl(ctx, "bootstrap", "gui/1", "x.plist")
		require.NoError(t, err)
	}
}

// TestNativeReplaceToleratesAJobAlreadyExiting covers a start that finds the
// job already SIGTERMed by someone else (an earlier stop of an older CLI,
// Jerboa Desktop): ESRCH from bootout means the job is already going.
func TestNativeReplaceToleratesAJobAlreadyExiting(t *testing.T) {
	f := &fakeLaunchd{service: "gui/1/x", registered: true, exitPolls: 5}
	useFakeLaunchd(t, f)
	ctx := context.Background()
	_, err := launchctl(ctx, "bootout", f.service) // the other party's bootout
	require.NoError(t, err)
	require.NoError(t, bootoutService(ctx, f.service))
	require.False(t, f.registered)
	_, err = launchctl(ctx, "bootstrap", "gui/1", "x.plist")
	require.NoError(t, err)
}

func TestNativeBootoutOfAnUnknownServiceIsANoop(t *testing.T) {
	f := &fakeLaunchd{service: "gui/1/x"}
	useFakeLaunchd(t, f)
	require.NoError(t, bootoutService(context.Background(), f.service))
	require.Equal(t, []string{"print"}, f.calls)
}

func TestNativeBootoutGivesUpOnAStuckJob(t *testing.T) {
	f := &fakeLaunchd{service: "gui/1/x", registered: true, exitPolls: 1 << 30}
	useFakeLaunchd(t, f)
	serviceGoneTimeout = 20 * time.Millisecond
	err := bootoutService(context.Background(), f.service)
	require.ErrorContains(t, err, "launchd still has gui/1/x")
}

func TestNativeBootoutReportsOtherFailures(t *testing.T) {
	prev := launchctl
	t.Cleanup(func() { launchctl = prev })
	launchctl = func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "print" {
			return nil, nil
		}
		return []byte("Boot-out failed: 1: Operation not permitted"), errors.New("exit status 1")
	}
	err := bootoutService(context.Background(), "gui/1/x")
	require.ErrorContains(t, err, "Operation not permitted")
}

func TestNativeBootoutStopsWithTheContext(t *testing.T) {
	f := &fakeLaunchd{service: "gui/1/x", registered: true, exitPolls: 1 << 30}
	useFakeLaunchd(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, bootoutService(ctx, f.service), context.DeadlineExceeded)
}

// fakeExitingDaemon is the managed daemon as prepareDaemonExit sees it.
type fakeExitingDaemon struct {
	info     api.DaemonInfo
	infoErr  error
	vms      []api.VMInfo
	keptVMs  bool
	shutdown error
}

func (f *fakeExitingDaemon) DaemonInfo(context.Context) (api.DaemonInfo, error) {
	return f.info, f.infoErr
}

func (f *fakeExitingDaemon) List(context.Context) ([]api.VMInfo, error) { return f.vms, nil }

func (f *fakeExitingDaemon) ShutdownKeepingVMs(context.Context) error {
	f.keptVMs = true
	return f.shutdown
}

// daemon restart asks the daemon to leave its VMs to the next one; daemon
// stop does not (the daemon stops them, and stop says so); a daemon from
// before keep_vms is not asked, and restart says its VMs end with it.
func TestPrepareDaemonExit(t *testing.T) {
	running := []api.VMInfo{{ID: "a", State: "running"}, {ID: "b", State: "stopped"}, {ID: "c", State: "running"}}
	for _, tc := range []struct {
		name     string
		d        fakeExitingDaemon
		restart  bool
		wantKeep bool
		wantMsg  string
	}{
		{"restart keeps the VMs", fakeExitingDaemon{info: api.DaemonInfo{Version: "0.1.4", KeepVMs: true}, vms: running}, true, true, ""},
		{"restart without VMs still asks", fakeExitingDaemon{info: api.DaemonInfo{Version: "0.1.4", KeepVMs: true}}, true, true, ""},
		{"restart of an older daemon", fakeExitingDaemon{info: api.DaemonInfo{Version: "0.1.3"}, vms: running}, true, false,
			"the running daemon (0.1.3) cannot leave its VMs to the next one: 2 running VMs will end with it\n"},
		{"restart, version unknown", fakeExitingDaemon{infoErr: errors.New("boom"), vms: running[:1]}, true, false,
			"the running daemon (version unknown) cannot leave its VMs to the next one: 1 running VM will end with it\n"},
		{"stop says the VMs are stopped", fakeExitingDaemon{info: api.DaemonInfo{KeepVMs: true}, vms: running}, false, false,
			"stopping 2 running VMs before the daemon exits\n"},
		{"stop without VMs", fakeExitingDaemon{info: api.DaemonInfo{KeepVMs: true}}, false, false, ""},
		{"a failed request is only a warning", fakeExitingDaemon{info: api.DaemonInfo{KeepVMs: true}, shutdown: errors.New("reset")}, true, true,
			"warning: could not ask the daemon to keep its VMs running across the restart: reset\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			d := tc.d
			prepareDaemonExit(context.Background(), &d, tc.restart, &stderr)
			require.Equal(t, tc.wantKeep, d.keptVMs)
			require.Equal(t, tc.wantMsg, stderr.String())
		})
	}
}
