package apiserver

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/vm"
)

// outliving makes VMs outlive the daemon, or not, for one test; limited
// VMs (CPUShares set) cannot outlive it, as on Linux.
func outliving(t *testing.T, outlive bool) {
	t.Helper()
	oldAll, oldOne := vmsOutliveDaemon, canOutliveDaemon
	vmsOutliveDaemon = func() bool { return outlive }
	canOutliveDaemon = func(v *vm.VM) bool { return outlive && v.Cfg.CPUShares == 0 }
	t.Cleanup(func() { vmsOutliveDaemon, canOutliveDaemon = oldAll, oldOne })
}

type shutdownFixture struct {
	s                      *Server
	mgr                    *vm.MockManager
	plain, rm, limited, s2 *vm.VM
}

func newShutdownFixture(t *testing.T) *shutdownFixture {
	t.Helper()
	ctx := context.Background()
	mgr := vm.NewMockManager()
	f := &shutdownFixture{s: &Server{mgr: mgr}, mgr: mgr}
	start := func(cfg vm.Config) *vm.VM {
		v, err := mgr.Create(ctx, cfg)
		require.NoError(t, err)
		require.NoError(t, mgr.Start(ctx, v.ID))
		return v
	}
	f.plain = start(vm.Config{Name: "plain"})
	f.rm = start(vm.Config{Name: "rm", AutoRemove: true})
	f.limited = start(vm.Config{Name: "limited", CPUShares: 512})
	stopped, err := mgr.Create(ctx, vm.Config{Name: "stopped"})
	require.NoError(t, err)
	f.s2 = stopped
	return f
}

func (f *shutdownFixture) registered(v *vm.VM) bool {
	_, err := f.mgr.Get(v.ID)
	return err == nil
}

// A daemon that stops (jerboa daemon stop, systemctl stop, a SIGTERM) stops
// its running VMs in order, as jerboa stop does, and removes the --rm ones.
func TestStopVMsOnShutdownStopsEveryRunningVM(t *testing.T) {
	outliving(t, true)
	f := newShutdownFixture(t)
	f.s.StopVMsOnShutdown(context.Background(), false)
	assert.Equal(t, vm.StateStopped, f.plain.GetState())
	assert.Equal(t, vm.StateStopped, f.limited.GetState())
	assert.False(t, f.registered(f.rm), "a VM run with --rm is removed once stopped")
	assert.True(t, f.registered(f.plain))
	assert.Equal(t, vm.StateCreated, f.s2.GetState(), "a VM that was not running is left alone")
}

// A daemon asked to leave its VMs to the next one (jerboa daemon restart,
// systemctl restart, an upgrade) leaves the running VMs running, except
// those that cannot outlive it, which it stops in order instead of leaving
// them to be killed.
func TestStopVMsOnShutdownKeepsWhatCanOutliveTheDaemon(t *testing.T) {
	outliving(t, true)
	f := newShutdownFixture(t)
	f.s.StopVMsOnShutdown(context.Background(), true)
	assert.Equal(t, vm.StateRunning, f.plain.GetState())
	assert.Equal(t, vm.StateRunning, f.rm.GetState())
	assert.True(t, f.registered(f.rm), "a kept --rm VM stays for the next daemon, which removes it when it stops")
	assert.Equal(t, vm.StateStopped, f.limited.GetState(), "a VM that cannot outlive the daemon is stopped in order")
}

// Where VMs end with the daemon (Windows, Linux without --runtime-dir) the
// daemon does not stop them: they end with it, as before.
func TestStopVMsOnShutdownLeavesVMsThatEndWithTheDaemon(t *testing.T) {
	outliving(t, false)
	f := newShutdownFixture(t)
	var stops atomic.Int32
	f.mgr.StopFn = func(context.Context, string) error { stops.Add(1); return nil }
	f.s.StopVMsOnShutdown(context.Background(), false)
	assert.Zero(t, stops.Load())
}

// The VMs are stopped together, so the daemon exits within one grace period
// whatever their number.
func TestStopVMsOnShutdownStopsTheVMsTogether(t *testing.T) {
	outliving(t, true)
	f := newShutdownFixture(t)
	var inFlight, most atomic.Int32
	release := make(chan struct{})
	f.mgr.StopFn = func(ctx context.Context, id string) error {
		n := inFlight.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		inFlight.Add(-1)
		return f.mgr.Kill(ctx, id) // the VM stops, as a real stop leaves it
	}
	done := make(chan struct{})
	go func() { f.s.StopVMsOnShutdown(context.Background(), false); close(done) }()
	require.Eventually(t, func() bool { return inFlight.Load() == 3 }, 10*time.Second, 10*time.Millisecond)
	close(release)
	<-done
	assert.Equal(t, int32(3), most.Load())
}

// Daemon.Shutdown records whether the VMs are kept before the shutdown
// begins; without params, as every client before keep_vms sends it, they are
// not.
func TestDaemonShutdownRecordsKeepVMs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params json.RawMessage
		keep   bool
	}{
		{"no params", nil, false},
		{"null", json.RawMessage(`null`), false},
		{"empty", json.RawMessage(`{}`), false},
		{"keep", json.RawMessage(`{"keep_vms":true}`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := make(chan struct{})
			s := &Server{shutdownFn: func() { close(called) }}
			_, rpcErr := s.handleDaemonShutdown(tc.params)
			require.Nil(t, rpcErr)
			<-called
			assert.Equal(t, tc.keep, s.KeepVMsOnShutdown())
		})
	}
	s := &Server{}
	_, rpcErr := s.handleDaemonShutdown(json.RawMessage(`{"keep_vms":"yes"}`))
	require.NotNil(t, rpcErr)
	assert.False(t, s.KeepVMsOnShutdown())
}
