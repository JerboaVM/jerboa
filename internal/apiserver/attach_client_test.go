//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// attachOver opens VM.Attach for id through the server's connection handler,
// as `jerboa run --attach` does (owner: as `run --attach --rm` does), and
// returns the client end once the daemon has accepted it.
func attachOver(t *testing.T, ctx context.Context, s *Server, id string, owner bool) net.Conn {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	go s.handle(ctx, server)
	require.NoError(t, client.SetDeadline(time.Now().Add(faultWait)))
	require.NoError(t, json.NewEncoder(client).Encode(api.Request{
		JSONRPC: "2.0", ID: 1, Method: "VM.Attach",
		Params: rawParams(t, api.AttachParams{ID: id, Framed: true, StopOnLeave: owner}),
	}))
	var resp api.Response
	require.NoError(t, json.NewDecoder(client).Decode(&resp))
	require.Nil(t, resp.Error)
	require.NoError(t, client.SetDeadline(time.Time{}))
	return client
}

// TestAttachClientThatLeavesStopsItsRmVM: the client of `run --attach --rm`
// goes away (Ctrl-C, a kill, a closed pipe) while the guest prints nothing.
// The daemon notices from the connection alone, stops the VM and --rm
// removes it. Without --rm the VM goes on running, and so it does when the
// client that leaves only watched it (the agent's attach, an older CLI).
func TestAttachClientThatLeavesStopsItsRmVM(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rm, owner bool
	}{
		{"owner with --rm", true, true},
		{"owner without --rm", false, true},
		{"watcher of an --rm VM", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mgr := vm.NewMockManager()
			s := &Server{mgr: mgr}
			v, err := mgr.Create(ctx, vm.Config{Attach: true, AutoRemove: tc.rm})
			require.NoError(t, err)
			require.NoError(t, mgr.Start(ctx, v.ID))
			removed := make(chan struct{})
			if tc.rm {
				go func() { s.autoRemove(ctx, v); close(removed) }()
			}

			client := attachOver(t, ctx, s, v.ID, tc.owner)
			require.Equal(t, vm.StateRunning, v.GetState())
			require.NoError(t, client.Close())

			if !tc.rm || !tc.owner {
				require.Never(t, func() bool { return v.GetState() != vm.StateRunning }, 300*time.Millisecond, 20*time.Millisecond,
					"the VM must outlive a client that does not own it with --rm")
				require.NoError(t, mgr.Stop(ctx, v.ID))
				if tc.rm {
					// Stopped by hand, it is removed as before.
					select {
					case <-removed:
					case <-time.After(faultWait):
						t.Fatal("--rm did not remove the VM once stopped")
					}
				}
				return
			}
			select {
			case <-removed:
			case <-time.After(faultWait):
				t.Fatalf("the VM whose client left is still %s and registered", v.GetState())
			}
			require.Equal(t, vm.StateStopped, v.GetState())
			_, err = mgr.Get(v.ID)
			require.Error(t, err, "--rm must remove the VM its client left")
		})
	}
}

// TestAttachClientLeavingIsNotADaemonShutdown: the connections a stopping
// daemon closes, and a client that leaves after its VM ended, stop nothing.
func TestAttachClientLeavingIsNotADaemonShutdown(t *testing.T) {
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr}
	v, err := mgr.Create(context.Background(), vm.Config{Attach: true, AutoRemove: true})
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))

	stopping, cancel := context.WithCancel(context.Background())
	cancel()
	require.False(t, s.attachClientLeft(stopping, v, v.AttachSession()), "a daemon shutting down closes the connection itself")

	ended := make(chan struct{})
	close(ended)
	require.False(t, s.attachClientLeft(context.Background(), v, &vm.AttachSession{Done: ended}), "the VM had ended already")
	require.Equal(t, vm.StateRunning, v.GetState())
}
