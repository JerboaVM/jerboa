//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// syncBuffer collects the output of a process another goroutine reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRunAttachShowsConsoleAndReturns runs a guest that prints and exits
// with `jerboa run --attach --rm`: the command must print the guest's
// output, return when the guest ends, and leave no VM behind.
func TestRunAttachShowsConsoleAndReturns(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	before := len(e.ps())

	res := e.runFor(2*time.Minute, "run", "probe", "--attach", "--rm", "-e", "PROBE_EXIT=0")
	require.Zerof(t, res.code, "run --attach of a guest that exits 0:\n%s", res.all())
	require.Contains(t, res.stdout, "PROBE_EXIT 0", "run --attach must print the guest's console")

	require.Eventually(t, func() bool { return len(e.ps()) == before }, 30*time.Second, 200*time.Millisecond,
		"--rm must remove the VM once the attached guest has ended")
}

// attachedFlood starts `jerboa run --attach --rm` on a guest that writes to
// its console without pause, and returns the CLI process and the VM once
// the output is flowing.
func attachedFlood(t *testing.T, e *env) (pid int, wait func(), vmID string, out *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := e.command(ctx, "run", "probe", "--attach", "--rm", "--name", "flood", "-e", "PROBE_FLOOD=1")
	out = &syncBuffer{}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	wait = func() {
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Errorf("the attached CLI did not exit")
		}
	}
	require.Eventually(t, func() bool { return strings.Contains(out.String(), "PROBE_FLOOD 100 ") }, 90*time.Second, 100*time.Millisecond,
		"the attached console never showed the guest's output")
	for _, v := range e.ps() {
		if v.Name == "flood" {
			vmID = v.ID
		}
	}
	require.NotEmpty(t, vmID, "the attached VM is not listed")
	e.vmIDs[vmID] = true
	require.Equal(t, "running", e.vmState(vmID))
	return cmd.Process.Pid, wait, vmID, out
}

// waitReaped waits for what must follow the end of an attached --rm guest
// whatever its reader does: the VM is stopped at once and its VMM process is
// gone, and the VM is removed once the daemon gives up on a reader that
// does not take the end of the stream (30 seconds).
func waitReaped(e *env, vmID string) {
	e.t.Helper()
	require.Eventuallyf(e.t, func() bool { st := e.vmState(vmID); return st == "stopped" || st == "" },
		20*time.Second, 200*time.Millisecond, "VM %s was not reaped: its state is still %q", vmID, e.vmState(vmID))
	e.waitNoVMM(vmID, 15*time.Second)
	e.waitGone(vmID, 60*time.Second)
}

// TestAttachedVMIsReapedWhenNobodyReads covers the console nobody reads any
// more. A guest floods its console under `run --attach --rm`; then the
// reader goes away.
//   - Killed outright (a crash, SIGKILL, a pipe closed under it): the VM is
//     the client's, so the daemon stops it by itself and --rm removes it.
//   - Interrupted (Ctrl-C): the CLI asks for the stop, shows the guest
//     going down and exits; --rm removes the VM.
//   - Frozen (a terminal in scroll lock, a pipe to a stuck program): the
//     client is still there, so the guest goes on; `jerboa stop` must then
//     stop it, and --rm remove it.
//
// In every case the VMM process must be gone: a console without a reader
// must not hold the VM. The cases share one daemon, which must still run
// the next guest afterwards.
func TestAttachedVMIsReapedWhenNobodyReads(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	for _, tc := range []struct {
		name   string
		leave  func(pid int) error
		frozen bool
	}{
		{name: "reader killed", leave: killPID},
		{name: "reader interrupted", leave: interruptPID},
		{name: "reader frozen", leave: freezePID, frozen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.t = t
			pid, wait, vmID, _ := attachedFlood(t, e)
			err := tc.leave(pid)
			if errors.Is(err, errors.ErrUnsupported) {
				// No Ctrl-C to send here: end the client as a crash would.
				require.NoError(t, killPID(pid))
				waitReaped(e, vmID)
				wait()
				t.Skipf("%s: no way to interrupt a process here", tc.name)
			}
			require.NoError(t, err)
			if !tc.frozen {
				waitReaped(e, vmID)
				wait()
				return
			}
			t.Cleanup(func() { _ = killPID(pid) })
			// The guest goes on writing with nobody taking its output:
			// far more than any buffer between the VMM and the reader
			// holds.
			time.Sleep(3 * time.Second)
			require.Equal(t, "running", e.vmState(vmID), "a reader that is still there must not stop the guest")

			res := e.runFor(60*time.Second, "stop", vmID)
			require.Zerof(t, res.code, "stop of a VM whose console nobody reads:\n%s", res.all())
			waitReaped(e, vmID)
			require.NoError(t, killPID(pid))
			wait()
		})
	}
	e.t = t

	// The daemon is not left wedged: it runs the next guest.
	res := e.runFor(2*time.Minute, "run", "probe", "--attach", "--rm", "-e", "PROBE_EXIT=0")
	require.Zerof(t, res.code, "run after the reaped VMs:\n%s", res.all())
	require.Contains(t, res.stdout, "PROBE_EXIT 0")
}

// TestAttachedGuestThatExitsWhileFlooding checks the other end of the same
// pipe: the guest ends by itself while its attached reader is frozen. The
// VM must still be reaped and removed.
func TestAttachedGuestThatExitsWhileFlooding(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	pid, wait, vmID, _ := attachedFlood(t, e)
	require.NoError(t, freezePID(pid))
	t.Cleanup(func() { _ = killPID(pid) })
	time.Sleep(2 * time.Second)

	// The VMM dies under the guest, as on a crash.
	require.NoError(t, killPID(e.vmmPID(vmID)))
	waitReaped(e, vmID)
	require.NoError(t, killPID(pid))
	wait()
	require.Empty(t, e.ps(), "the VM must be gone")
}

// TestRunAttachRmInterruptedTwice: Ctrl-C asks for the stop of a `run
// --attach --rm` guest that takes its time to go down, and a second Ctrl-C
// leaves at once. The CLI ends as a command interrupted by the user (130),
// says the daemon stops and removes the VM, and shows no error of the attach
// it cut short; the daemon then does what it said.
func TestRunAttachRmInterruptedTwice(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := e.command(ctx, "run", "probe", "--attach", "--rm", "--name", "twice", "-e", "PROBE_IGNORE_TERM=1")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, errOut
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	require.Eventually(t, func() bool { return strings.Contains(out.String(), "PROBE_IGNORE_TERM") }, 90*time.Second, 100*time.Millisecond,
		"the attached console never showed the guest's output")
	vmID := ""
	for _, v := range e.ps() {
		if v.Name == "twice" {
			vmID = v.ID
		}
	}
	require.NotEmpty(t, vmID, "the attached VM is not listed")
	e.vmIDs[vmID] = true

	if err := interruptPID(cmd.Process.Pid); errors.Is(err, errors.ErrUnsupported) {
		_ = killPID(cmd.Process.Pid)
		t.Skip("no way to interrupt a process here")
	} else {
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return strings.Contains(errOut.String(), "stopping twice") }, 10*time.Second, 50*time.Millisecond,
		"the first Ctrl-C did not ask for the stop:\n%s", errOut.String())
	require.NoError(t, interruptPID(cmd.Process.Pid))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a second Ctrl-C must leave without waiting for the guest")
	}
	require.Equalf(t, 130, cmd.ProcessState.ExitCode(), "stderr:\n%s", errOut.String())
	require.Contains(t, errOut.String(), "left twice: the daemon stops it and removes it")
	require.NotContains(t, errOut.String(), "Error", "leaving is what the user asked for, not a failure")
	waitReaped(e, vmID)
}

// TestRunAttachRmClientGoneBeforeAttach: the client of a `run --attach
// --rm` dies after the daemon started its VM and before it attached (the
// run's VM.Run and VM.Attach are two requests). The VM was the client's
// from the run on: the daemon stops it and --rm removes it, instead of
// leaving a guest nobody asked to keep.
func TestRunAttachRmClientGoneBeforeAttach(t *testing.T) {
	e := newEnv(t)
	digest := e.buildProbe()
	c, err := api.DialWithToken("unix://"+e.sock, "")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	info, err := c.Run(ctx, api.RunParams{
		Image: digest, Memory: "256M", CPUs: 1, Name: "gone",
		Attach: true, AutoRemove: true, StopOnLeave: true,
	})
	require.NoError(t, err)
	e.vmIDs[info.ID] = true
	require.Equal(t, "running", e.vmState(info.ID))
	// The client goes away as a killed process's connection does.
	require.NoError(t, c.Close())
	waitReaped(e, info.ID)
}
