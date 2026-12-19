package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// vmsOutliveDaemon is vm.VMMsOutliveDaemon, which tests replace.
var vmsOutliveDaemon = vm.VMMsOutliveDaemon

// canOutliveDaemon is vm.CanOutliveDaemon, which tests replace.
var canOutliveDaemon = vm.CanOutliveDaemon

// shutdownStopTimeout bounds the stops StopVMsOnShutdown makes, beyond the
// grace each one already has: a stop asks the guest to power down and kills
// its VMM after the manager's grace, so this is only reached by a stop that
// is stuck. A variable so tests can shorten it.
var shutdownStopTimeout = 2 * time.Minute

// handleDaemonShutdown makes the daemon exit. With ShutdownParams.KeepVMs the
// running VMs are left running for the daemon that replaces this one; the
// choice is recorded before the shutdown begins, so a SIGTERM that follows
// (launchd's bootout) does not change it.
func (s *Server) handleDaemonShutdown(params json.RawMessage) (any, *api.RPCError) {
	var p api.ShutdownParams
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
		}
	}
	if p.KeepVMs {
		s.keepVMs.Store(true)
	}
	if s.shutdownFn != nil {
		go s.shutdownFn()
	}
	return map[string]string{"status": "ok"}, nil
}

// KeepVMsOnShutdown reports whether a client asked the daemon to leave its
// running VMs running when it exits (Daemon.Shutdown with KeepVMs).
func (s *Server) KeepVMsOnShutdown() bool { return s.keepVMs.Load() }

// StopVMsOnShutdown stops, in order, the running VMs of a daemon that is
// exiting, after Serve has returned. It does nothing when VMs end with the
// daemon anyway (Windows, Linux without --runtime-dir). Otherwise every
// running VM is stopped as jerboa stop stops it (the guest is asked to power
// down and its VMM is killed after the grace) and a VM run with --rm is then
// removed, unless keep is set: then only the VMs that cannot outlive the
// daemon (on Linux, those with resource limits) are stopped, and the others
// keep running for the daemon that replaces this one, which takes them over.
//
// The stops run together, each bounded by shutdownStopTimeout, so a daemon
// stops within one grace period whatever the number of VMs. ctx is not the
// daemon's, which has ended by now.
func (s *Server) StopVMsOnShutdown(ctx context.Context, keep bool) {
	if !vmsOutliveDaemon() {
		return
	}
	var stop []*vm.VM
	kept := 0
	for _, v := range s.mgr.List() {
		switch v.GetState() {
		case vm.StateStarting, vm.StateRunning, vm.StateStopping:
		default:
			continue
		}
		if keep && canOutliveDaemon(v) {
			kept++
			continue
		}
		stop = append(stop, v)
	}
	if kept > 0 {
		slog.Info("jerboad: leaving the running VMs to the next daemon", "count", kept)
	}
	if len(stop) == 0 {
		return
	}
	slog.Info("jerboad: stopping the running VMs before exiting", "count", len(stop))
	ctx, cancel := context.WithTimeout(ctx, shutdownStopTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, v := range stop {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.stopOnShutdown(ctx, v)
		}()
	}
	wg.Wait()
}

// stopOnShutdown stops v and, when it was run with --rm, removes it.
func (s *Server) stopOnShutdown(ctx context.Context, v *vm.VM) {
	if err := s.mgr.Stop(ctx, v.ID); err != nil {
		slog.Warn("jerboad: stop vm on shutdown", "vm_id", v.ID, "err", err)
		return
	}
	if s.collectors != nil {
		s.collectors.VMStopsTotal.Inc()
	}
	// Stop returns once the VMM has exited or been killed; the VM is
	// stopped, and recorded so, when its monitor has seen the exit (a VM
	// taken over from the previous daemon is polled for it).
	select {
	case <-v.Done():
	case <-ctx.Done():
		slog.Warn("jerboad: vm did not stop in time; the next daemon finds it stopped", "vm_id", v.ID)
		return
	}
	if !v.Cfg.AutoRemove {
		return
	}
	backoff := autoRemoveRetryMin
	for {
		err := s.removeAutoRemoved(ctx, v, time.Now().Add(autoRemoveRetryFor))
		if err == nil || errors.Is(err, vm.ErrVMReplaced) {
			return
		}
		if !errors.Is(err, vm.ErrVMBusy) {
			slog.Warn("jerboad: remove --rm vm on shutdown", "vm_id", v.ID, "err", err)
			return
		}
		select {
		case <-ctx.Done():
			slog.Warn("jerboad: remove --rm vm on shutdown: out of time; the next daemon removes it", "vm_id", v.ID)
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, autoRemoveRetryMax)
	}
}
