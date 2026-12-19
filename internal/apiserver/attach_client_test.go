//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"encoding/json"
	"io"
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

// runOver issues VM.Run through the server's connection handler, as `jerboa
// run --attach` does (owner: as `run --attach --rm` does), and returns the
// client end and the VM once the daemon has answered.
func runOver(t *testing.T, e *faultEnv, owner bool) (net.Conn, *vm.VM) {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	go e.s.handle(context.Background(), server)
	require.NoError(t, client.SetDeadline(time.Now().Add(faultWait)))
	require.NoError(t, json.NewEncoder(client).Encode(api.Request{
		JSONRPC: "2.0", ID: 1, Method: "VM.Run",
		Params: rawParams(t, api.RunParams{ImagePath: "/images/app.img", Memory: "256M", Attach: true, AutoRemove: true, StopOnLeave: owner}),
	}))
	var resp api.Response
	require.NoError(t, json.NewDecoder(client).Decode(&resp))
	require.Nil(t, resp.Error)
	require.NoError(t, client.SetDeadline(time.Time{}))
	var info api.VMInfo
	require.NoError(t, json.Unmarshal(resp.Result, &info))
	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	return client, v
}

// TestRunClientThatLeavesBeforeAttachStopsItsRmVM: the client of `run
// --attach --rm` dies after VM.Run and before VM.Attach. The VM is its own
// from the run on: the daemon stops it once the connection ends, and --rm
// removes it at once, without waiting for an attach that cannot come. A run
// that did not ask for it (an older CLI, run --rm without --attach) leaves
// the VM running as before.
func TestRunClientThatLeavesBeforeAttachStopsItsRmVM(t *testing.T) {
	t.Run("owner", func(t *testing.T) {
		e := newFaultEnv(t)
		client, v := runOver(t, e, true)
		require.Equal(t, vm.StateRunning, v.GetState())
		start := time.Now()
		require.NoError(t, client.Close())
		require.Eventually(t, func() bool {
			_, err := e.mgr.Get(v.ID)
			return err != nil
		}, faultWait, faultTick, "the VM of a run whose client left is still %s and registered", v.GetState())
		require.Equal(t, vm.StateStopped, v.GetState())
		require.Less(t, time.Since(start), 5*time.Second, "--rm must not wait for an attach that cannot come")
	})
	t.Run("not the owner", func(t *testing.T) {
		e := newFaultEnv(t)
		client, v := runOver(t, e, false)
		require.NoError(t, client.Close())
		require.Never(t, func() bool { return v.GetState() != vm.StateRunning }, 300*time.Millisecond, 20*time.Millisecond,
			"a run that did not ask for it leaves the VM running")
	})
	t.Run("owner attach that fails", func(t *testing.T) {
		// An attach the daemon refuses takes nothing over: the VM is
		// still the run's, and stopped when the connection ends.
		e := newFaultEnv(t)
		server, client := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		go e.s.handle(context.Background(), server)
		require.NoError(t, client.SetDeadline(time.Now().Add(faultWait)))
		enc, dec := json.NewEncoder(client), json.NewDecoder(client)
		require.NoError(t, enc.Encode(api.Request{
			JSONRPC: "2.0", ID: 1, Method: "VM.Run",
			Params: rawParams(t, api.RunParams{ImagePath: "/images/app.img", Memory: "256M", Attach: true, AutoRemove: true, StopOnLeave: true}),
		}))
		var resp api.Response
		require.NoError(t, dec.Decode(&resp))
		require.Nil(t, resp.Error)
		var info api.VMInfo
		require.NoError(t, json.Unmarshal(resp.Result, &info))
		v, err := e.mgr.Get(info.ID)
		require.NoError(t, err)
		// The owner's attach of its own VM fails after the VM is found:
		// its console is not there to stream.
		v.AttachSession().Reader = nil
		require.NoError(t, enc.Encode(api.Request{
			JSONRPC: "2.0", ID: 2, Method: "VM.Attach",
			Params: rawParams(t, api.AttachParams{ID: v.ID, Framed: true, StopOnLeave: true}),
		}))
		resp = api.Response{}
		require.NoError(t, dec.Decode(&resp))
		require.NotNil(t, resp.Error)
		_ = client.Close()
		require.Eventually(t, func() bool {
			_, err := e.mgr.Get(v.ID)
			return err != nil
		}, faultWait, faultTick, "the VM of a run whose attach failed is still %s and registered", v.GetState())
	})
	t.Run("hand-over only once the attach has started", func(t *testing.T) {
		e := newFaultEnv(t)
		require.Equal(t, []string{"x"}, appendOwnedRun(nil, rawParams(t, api.RunParams{Attach: true, AutoRemove: true, StopOnLeave: true}), api.VMInfo{ID: "x"}))
		require.Empty(t, appendOwnedRun(nil, rawParams(t, api.RunParams{AutoRemove: true, StopOnLeave: true}), api.VMInfo{ID: "x"}), "run -d --rm owns nothing")
		detached, err := e.mgr.Create(context.Background(), vm.Config{AutoRemove: true})
		require.NoError(t, err)
		require.NoError(t, e.mgr.Start(context.Background(), detached.ID))
		var handed []string
		server, client := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, client) }()
		e.s.handleAttach(context.Background(), rawParams(t, api.AttachParams{ID: detached.ID, StopOnLeave: true}), server, nil, 1,
			func(id string) { handed = append(handed, id) })
		require.Empty(t, handed, "an attach refused (not started in attach mode) takes nothing over")
		_ = client.Close()
		_ = server.Close()
	})
}
