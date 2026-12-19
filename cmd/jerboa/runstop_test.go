package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestInterruptStopsTheRmVM: the first Ctrl-C of `run --attach --rm` asks
// for the stop and keeps the console; the second leaves at once.
func TestInterruptStopsTheRmVM(t *testing.T) {
	sigs := make(chan os.Signal, 2)
	var out lockedBuffer
	stops := make(chan struct{}, 2)
	ctx, end, left := stopOnInterrupt(context.Background(), sigs, &out, "web", func(ctx context.Context) error {
		stops <- struct{}{}
		<-ctx.Done() // a guest that takes its time to power down
		return ctx.Err()
	})
	defer end()

	sigs <- os.Interrupt
	select {
	case <-stops:
	case <-time.After(5 * time.Second):
		t.Fatal("the interrupt did not ask the daemon to stop the VM")
	}
	require.NoError(t, ctx.Err(), "the console must go on streaming while the VM stops")
	require.Contains(t, out.String(), "stopping web")
	require.Nil(t, left(), "the first interrupt does not leave")

	sigs <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a second interrupt must leave at once")
	}
	require.Equal(t, syscall.SIGTERM, left(), "the signal that left decides the status")
	require.Empty(t, stops, "the stop is asked for once")
	require.NotContains(t, out.String(), "warning", "a stop cut short by leaving is not a failure")
}

// TestInterruptWhoseStopFailsLeaves: a stop request that fails ends the
// attach, so the daemon stops the VM of the client that went away.
func TestInterruptWhoseStopFailsLeaves(t *testing.T) {
	sigs := make(chan os.Signal, 1)
	var out lockedBuffer
	ctx, end, left := stopOnInterrupt(context.Background(), sigs, &out, "web", func(context.Context) error {
		return errors.New("connect to daemon: refused")
	})
	defer end()
	sigs <- os.Interrupt
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a failed stop must end the attach")
	}
	require.Contains(t, out.String(), "warning: stop web: connect to daemon: refused")
	require.Equal(t, os.Interrupt, left())
}

// TestNoInterruptNoStop: an attach that ends by itself stops nothing.
func TestNoInterruptNoStop(t *testing.T) {
	ctx, end, left := stopOnInterrupt(context.Background(), make(chan os.Signal), &lockedBuffer{}, "web", func(context.Context) error {
		t.Error("nothing asked for a stop")
		return nil
	})
	end()
	require.Error(t, ctx.Err(), "the watch's context ends with it")
	require.Nil(t, left(), "nothing made it leave")
}

// TestInterruptLeavesAnAttachWithoutRm: without --rm, the first Ctrl-C
// leaves the console and the VM goes on.
func TestInterruptLeavesAnAttachWithoutRm(t *testing.T) {
	sigs := make(chan os.Signal, 1)
	ctx, end, left := leaveOnInterrupt(context.Background(), sigs)
	defer end()
	require.Nil(t, left())
	sigs <- os.Interrupt
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("an interrupt must leave the attach")
	}
	require.Equal(t, os.Interrupt, left())
}

// TestLeftAttachSaysWhatBecomesOfTheVM (F2): a run --attach that the user
// cut short ends with the status of the signal and one line about the VM,
// not with the error of the attach (`context canceled (read attach output:
// frame read header: … i/o timeout)`, status 1).
func TestLeftAttachSaysWhatBecomesOfTheVM(t *testing.T) {
	var out bytes.Buffer
	err := leftAttach(&out, "web", true, os.Interrupt)
	var status exitStatus
	require.ErrorAs(t, err, &status)
	require.Equal(t, exitStatus(130), status)
	require.Equal(t, "\nleft web: the daemon stops it and removes it\n", out.String())

	out.Reset()
	err = leftAttach(&out, "web", false, syscall.SIGTERM)
	require.ErrorAs(t, err, &status)
	require.Equal(t, exitStatus(143), status)
	require.Contains(t, out.String(), "left web: it keeps running")
}
