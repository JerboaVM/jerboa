//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// A stop of a run --rm VM returns once the VM is removed, so that its name
// can be used again at once: jerboa run --rm --name rr …; jerboa stop rr;
// jerboa run --rm --name rr … used to fail now and then with "vm name "rr"
// is already in use" (F-B of the v0.1.4 rc1 report). The removal is made to
// find the VM busy first, as it does while a Firecracker stop still holds
// its lifecycle claim, which delays it by a retry.
func TestStopOfAnAutoRemovedVMReturnsOnceItIsRemoved(t *testing.T) {
	for _, tc := range []struct {
		method string
		params func(id string) any
	}{
		{"VM.Stop", func(id string) any { return api.StopParams{ID: id} }},
		{"VM.Stop", func(id string) any { return api.StopParams{ID: id, Force: true} }},
		{"VM.Kill", func(id string) any { return api.IDParams{ID: id} }},
	} {
		t.Run(tc.method, func(t *testing.T) {
			e := newFaultEnv(t)
			e.mgr.RemoveFn = func(context.Context, string) error {
				e.mgr.RemoveFn = nil // the retry removes it
				return vm.ErrVMBusy
			}
			info, rpcErr := e.run(api.RunParams{Name: "rr", NetworkName: faultNet, AutoRemove: true})
			require.Nil(t, rpcErr)

			_, rpcErr = e.call(tc.method, tc.params(info.ID))
			require.Nil(t, rpcErr)
			require.Empty(t, e.mgr.List(), "%s returned before the --rm VM was removed", tc.method)

			_, rpcErr = e.run(api.RunParams{Name: "rr", NetworkName: faultNet, AutoRemove: true})
			require.Nil(t, rpcErr, "the name of a stopped --rm VM must be free once stop returns")
		})
	}
}

// A removal that cannot finish does not hold the stop for more than
// autoRemoveStopWait: the VM is stopped, and is removed once nothing holds
// it.
func TestStopOfAnAutoRemovedVMWaitsForItsRemovalBoundedly(t *testing.T) {
	e := newFaultEnv(t)
	wait := autoRemoveStopWait
	autoRemoveStopWait = 200 * time.Millisecond
	t.Cleanup(func() { autoRemoveStopWait = wait })
	busy := make(chan struct{})
	t.Cleanup(func() { close(busy) })
	e.mgr.RemoveFn = func(ctx context.Context, _ string) error {
		<-busy
		return vm.ErrVMReplaced
	}
	info, rpcErr := e.run(api.RunParams{Name: "rr", NetworkName: faultNet, AutoRemove: true})
	require.Nil(t, rpcErr)

	start := time.Now()
	_, rpcErr = e.call("VM.Stop", api.StopParams{ID: info.ID})
	require.Nil(t, rpcErr)
	require.Less(t, time.Since(start), autoRemoveStopWait+5*time.Second)
	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	require.Equal(t, vm.StateStopped, v.GetState())
}

// A stop of a VM without --rm does not wait for anything.
func TestStopOfAVMWithoutAutoRemoveDoesNotWait(t *testing.T) {
	e := newFaultEnv(t)
	info, rpcErr := e.run(api.RunParams{Name: "kept", NetworkName: faultNet})
	require.Nil(t, rpcErr)
	_, rpcErr = e.call("VM.Stop", api.StopParams{ID: info.ID})
	require.Nil(t, rpcErr)
	require.Len(t, e.mgr.List(), 1)
}
