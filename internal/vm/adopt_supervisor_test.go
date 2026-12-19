//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// signalRecorder is the supervisor process of an adopted VM.
type signalRecorder struct {
	mu      sync.Mutex
	signals []os.Signal
}

func (p *signalRecorder) kill() error { return nil }

func (p *signalRecorder) signal(sig os.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.signals = append(p.signals, sig)
	return nil
}

func (p *signalRecorder) got() []os.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]os.Signal(nil), p.signals...)
}

// fakeStateSupervisor answers GET / on a Unix socket with the state state holds.
func fakeStateSupervisor(t *testing.T, state *atomic.Value) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jas")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"` + state.Load().(string) + `","exit_code":0}`))
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

// The supervisor of a VM taken over from the previous daemon outlives its
// guest, and is ended once the guest has exited, also while this daemon
// shuts down: the daemon stops its VMs after its own context has ended, and
// a supervisor left waiting kept its VM "stopping" for the whole grace.
func TestEndAdoptedSupervisorOutlivesTheDaemonContext(t *testing.T) {
	var state atomic.Value
	state.Store("Running")
	socket := fakeStateSupervisor(t, &state)
	v := &VM{ID: "adopted", done: make(chan struct{})}
	proc := &signalRecorder{}
	daemon, shutdown := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { endAdoptedSupervisor(daemon, v, socket, proc); close(done) }()

	time.Sleep(3 * adoptedExitPoll)
	require.Empty(t, proc.got(), "a supervisor whose guest runs is left alone")
	shutdown() // the daemon shuts down, then stops the VM
	state.Store("Exited")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the supervisor of an exited guest was not ended once the daemon's context ended")
	}
	require.Len(t, proc.got(), 1)
}

// Once the VM is stopped (its supervisor gone) nothing is watched.
func TestEndAdoptedSupervisorReturnsWhenTheVMStops(t *testing.T) {
	var state atomic.Value
	state.Store("Running")
	socket := fakeStateSupervisor(t, &state)
	v := &VM{ID: "adopted", done: make(chan struct{})}
	proc := &signalRecorder{}
	done := make(chan struct{})
	go func() { endAdoptedSupervisor(context.Background(), v, socket, proc); close(done) }()
	close(v.done)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the watch of a stopped VM did not end")
	}
	require.Empty(t, proc.got())
}
