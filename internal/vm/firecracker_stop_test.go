//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// recordingProcess is a VMM that records what it is sent. exited, when
// set, is what its monitor does once a kill ends it.
type recordingProcess struct {
	signaled, killed bool
	exited           func()
}

func (p *recordingProcess) kill() error {
	p.killed = true
	if p.exited != nil {
		p.exited()
	}
	return nil
}

func (p *recordingProcess) signal(os.Signal) error { p.signaled = true; return nil }

// Stopping by name must reach the shutdown endpoint named after the resolved
// ID. An accepted request leaves the VMM running until the guest powers off.
func TestFirecrackerStopByNameUsesResolvedSocket(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "kernel")
	v, err := m.store.Create(Config{Name: "pg-server", Memory: "128M"})
	require.NoError(t, err)
	v.State = StateRunning
	proc := &recordingProcess{}
	v.proc = proc
	var socket string
	m.shutdownAPI = func(path string) error {
		socket = path
		return v.transition(StateStopped)
	}

	require.NoError(t, m.Stop(context.Background(), "pg-server"))
	require.Equal(t, m.shutdownPath(v.ID), socket)
	require.False(t, proc.signaled, "an accepted request must not fall back to SIGTERM")
	require.False(t, proc.killed)
}

// A shutdown request the VMM does not take (its API is gone) must not cost the whole grace period: Stop terminates the VMM.
func TestFirecrackerStopGuestRejectsSignalsVMM(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "kernel")
	m.shutdownGrace = 20 * time.Millisecond
	m.shutdownAPI = func(string) error { return errors.New("connection reset") }
	v, err := m.store.Create(Config{Name: "app", Memory: "128M"})
	require.NoError(t, err)
	v.State = StateRunning
	proc := &recordingProcess{exited: func() { _ = v.transition(StateStopped) }}
	v.proc = proc

	start := time.Now()
	require.NoError(t, m.Stop(context.Background(), "app"))
	require.Less(t, time.Since(start), time.Second)
	require.True(t, proc.signaled, "the VMM gets SIGTERM")
	require.True(t, proc.killed, "and SIGKILL once the grace period expires")
}

// A guest that accepts the request but never powers off is killed once the
// grace period expires, without a SIGTERM that would cut its shutdown short.
func TestFirecrackerStopAcceptedButHungIsKilled(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "kernel")
	m.shutdownGrace = 20 * time.Millisecond
	m.shutdownAPI = func(string) error { return nil }
	v, err := m.store.Create(Config{Name: "hung", Memory: "128M"})
	require.NoError(t, err)
	v.State = StateRunning
	proc := &recordingProcess{exited: func() { _ = v.transition(StateStopped) }}
	v.proc = proc

	require.NoError(t, m.Stop(context.Background(), "hung"))
	require.False(t, proc.signaled)
	require.True(t, proc.killed)
}

// TestStopReturnsWithTheVMStopped (F3): once a stop kills the VMM, the
// monitor still has the VM's network, cgroup and files to tear down before
// it marks the VM stopped (about a second on Linux). stop --force, and a
// stop whose guest outlives the grace, return only then: a `jerboa rm`
// right after them must not find the VM stopping.
func TestStopReturnsWithTheVMStopped(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*FirecrackerManager, string) error
	}{
		{"stop --force", func(m *FirecrackerManager, id string) error { return m.Kill(context.Background(), id) }},
		{"stop after the grace", func(m *FirecrackerManager, id string) error { return m.Stop(context.Background(), id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fakeManager(t, true)
			// A guest that takes the request and never powers off.
			m.shutdownAPI = func(string) error { return nil }
			m.shutdownGrace = 20 * time.Millisecond
			v, err := m.Create(context.Background(), faultCfg(t))
			require.NoError(t, err)
			require.NoError(t, m.Start(context.Background(), v.ID))
			v.mu.Lock()
			teardown := v.hostCleanup
			v.hostCleanup = func() {
				time.Sleep(300 * time.Millisecond)
				if teardown != nil {
					teardown()
				}
			}
			v.mu.Unlock()

			require.NoError(t, tc.stop(m, v.ID))
			require.Equal(t, StateStopped, v.GetState(), "the VM must be stopped when the stop returns")
			require.NoError(t, m.Remove(context.Background(), v.ID), "a rm right after the stop")
		})
	}
}
