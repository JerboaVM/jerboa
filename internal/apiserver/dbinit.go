package apiserver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/dbinit"
	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

// dbInitTimeout bounds a first run's initialization: booting the server,
// the statements, and stopping it. resourceMu is held all along.
const dbInitTimeout = 3 * time.Minute

// dbInitStopTimeout bounds the graceful stop of the initialization VM.
const dbInitStopTimeout = 60 * time.Second

// pendingInit is the initialization a run asks for.
type pendingInit struct {
	plan *dbinit.Plan
	// disk is the data volume's disk; its record says it was done.
	disk   string
	volume string
}

// planInit decides whether this run initializes the database of an image
// with [init]: only when it sets one of the engine's variables and the
// volume on the data directory has no record of an earlier initialization.
// It returns nil, with a notice when the variables are ignored.
func planInit(t *runTemplates, vols []api.VolumeMountSpec) (*pendingInit, []string, *api.RPCError) {
	if t.img == nil || t.img.Spec.Init == nil {
		return nil, nil, nil
	}
	init := t.img.Spec.Init
	plan, err := dbinit.NewPlan(init, t.given, t.values)
	if err != nil {
		return nil, nil, &api.RPCError{Code: -32602, Message: err.Error()}
	}
	if plan == nil {
		return nil, nil, nil
	}
	var data *api.VolumeMountSpec
	for i := range vols {
		if vols[i].GuestPath == init.Data {
			data = &vols[i]
		}
	}
	if data == nil {
		return nil, nil, &api.RPCError{Code: -32602, Message: fmt.Sprintf(
			"%s %s the database on its volume: mount one on %s (-v NAME:%s)",
			strings.Join(plan.Vars, ", "), initVerb(plan.Vars), init.Data, init.Data)}
	}
	if data.ReadOnly {
		return nil, nil, &api.RPCError{Code: -32602, Message: fmt.Sprintf(
			"%s %s the database on its volume, and the volume on %s is read-only", strings.Join(plan.Vars, ", "), initVerb(plan.Vars), init.Data)}
	}
	name := volumeName(*data)
	rec, done, err := volume.ReadInit(data.DiskPath)
	if err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if done {
		return nil, []string{fmt.Sprintf(
			"%s not applied: the database on volume %s was initialized on %s, and initialization runs once",
			strings.Join(plan.Vars, ", "), name, rec.At.UTC().Format(time.DateOnly))}, nil
	}
	return &pendingInit{plan: plan, disk: data.DiskPath, volume: name}, nil, nil
}

// initVerb agrees with the variables that initialize a database.
func initVerb(vars []string) string {
	if len(vars) == 1 {
		return "initializes"
	}
	return "initialize"
}

func volumeName(m api.VolumeMountSpec) string {
	if m.Name != "" {
		return m.Name
	}
	if m.Label != "" {
		return m.Label
	}
	return m.GuestPath
}

// firstInit initializes the database of a first run before its VM is
// created: it boots the image once, on its own, with the run's volumes and
// a configuration volume of its own (which, for MySQL, holds the
// statements), reachable only from this host, initializes the server, stops
// it, and records on the data volume that it was done. cfg is the run's VM;
// nothing of it is changed. Called with resourceMu held.
func (s *Server) firstInit(ctx context.Context, cfg vm.Config, t *runTemplates, pending *pendingInit) (string, *api.RPCError) {
	ctx, cancel := context.WithTimeout(ctx, dbInitTimeout)
	defer cancel()
	plan := pending.plan

	tmp := cfg
	tmp.Name = ""
	tmp.Attach = false
	tmp.HealthCheck = nil
	tmp.Restart = vm.RestartConfig{}
	tmp.Compose = nil
	tmp.NetworkAliases = nil
	tmp.PortMaps = nil
	tmp.IPAddress, tmp.GatewayIP, tmp.SubnetMask = "", "", ""
	tmp.Volumes = nil
	for _, m := range cfg.Volumes {
		if !s.isConfigVolume(m.DiskPath) {
			tmp.Volumes = append(tmp.Volumes, m)
		}
	}
	initVolume, rerr := s.makeConfigVolume(ctx, t.img, t.values, plan.InitSQL())
	if rerr != nil {
		return "", rerr
	}
	defer s.removeConfigVolume(initVolume.DiskPath)
	tmp.Volumes = append(tmp.Volumes, volumeMountsFromSpec([]api.VolumeMountSpec{*initVolume})...)

	// The server is reached from this host only, through a port of its own
	// forwarded on 127.0.0.1. Guest networks are switches inside the daemon,
	// with no address on the host: the guest's own address is not reachable
	// from here. Where a VM publishes ports through a network (Linux), it
	// takes an address on the default network for the forward to lead to.
	port, err := freeLocalPort(ctx)
	if err != nil {
		return "", &api.RPCError{Code: -32000, Message: "initialization: " + err.Error()}
	}
	tmp.PortMaps = []vm.PortMap{{HostPort: port, GuestPort: uint16(plan.Init.Port), Protocol: vm.ProtocolTCP, BindAddr: "127.0.0.1"}} //nolint:gosec // G115: Init.Validate keeps the port in 1-65535.
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	tmp.NetworkName = ""
	if portsJoinDefaultNetwork {
		created, rerr := s.ensureDefaultNetwork()
		if rerr != nil {
			return "", rerr
		}
		if created {
			defer s.dropUnusedDefaultNetwork()
		}
		n, err := s.netStore.Get(netconst.DefaultNetwork)
		if err != nil {
			return "", &api.RPCError{Code: -32000, Message: err.Error()}
		}
		ip, err := s.netStore.AllocateIP(netconst.DefaultNetwork)
		if err != nil {
			return "", &api.RPCError{Code: -32000, Message: "initialization: allocate ip: " + err.Error()}
		}
		defer func() {
			if err := s.netStore.ReleaseIP(netconst.DefaultNetwork, ip.String()); err != nil {
				slog.Warn("initialization: release ip", "ip", ip.String(), "err", err)
			}
		}()
		tmp.NetworkName = netconst.DefaultNetwork
		tmp.IPAddress, tmp.GatewayIP, tmp.SubnetMask = ip.String(), n.Gateway, maskFromCIDR(n.Subnet)
	}

	v, err := s.mgr.Create(ctx, tmp)
	if err != nil {
		return "", &api.RPCError{Code: -32000, Message: "initialization: " + err.Error()}
	}
	slog.Info("database initialization: started", "vm_id", v.ID, "engine", plan.Init.Engine, "volume", pending.volume, "vars", strings.Join(plan.Vars, ","))
	defer s.dropInitVM(v)
	if err := s.mgr.Start(ctx, v.ID); err != nil {
		return "", &api.RPCError{Code: -32000, Message: "initialization: " + err.Error()}
	}
	alive := func() bool {
		st := v.GetState()
		return st == vm.StateStarting || st == vm.StateRunning
	}
	run := s.initDatabase
	if run == nil {
		run = func(ctx context.Context, plan *dbinit.Plan, addr string, alive func() bool) (dbinit.Result, error) {
			return plan.Run(ctx, addr, alive)
		}
	}
	res, runErr := run(ctx, plan, addr, alive)
	// Stopped gracefully either way, so what the server wrote is on the volume.
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), dbInitStopTimeout)
	defer stopCancel()
	stopErr := s.mgr.Stop(stopCtx, v.ID)
	if runErr != nil {
		msg := fmt.Sprintf("initialize the %s database on volume %s: %v", plan.Init.Engine, pending.volume, runErr)
		if !alive() {
			msg += fmt.Sprintf(" (is volume %s seeded with the server's data directory, jerboa volume create --seed-pkg? Run the image once without %s to see the server's log)",
				pending.volume, strings.Join(plan.Vars, ", "))
		}
		return "", &api.RPCError{Code: -32000, Message: msg}
	}
	if stopErr != nil {
		return "", &api.RPCError{Code: -32000, Message: fmt.Sprintf("initialization: stop the server: %v", stopErr)}
	}
	if err := volume.WriteInit(pending.disk, volume.InitRecord{Engine: plan.Init.Engine, Applied: res.Applied, At: time.Now()}); err != nil {
		return "", &api.RPCError{Code: -32000, Message: err.Error()}
	}
	slog.Info("database initialization: done", "engine", plan.Init.Engine, "volume", pending.volume, "applied", res.Applied)
	if !res.Applied {
		return fmt.Sprintf("%s not applied: the database on volume %s was initialized before (its first account no longer logs in); it is left as it was",
			strings.Join(plan.Vars, ", "), pending.volume), nil
	}
	return fmt.Sprintf("initialized the %s database on volume %s from %s", plan.Init.Engine, pending.volume, strings.Join(plan.Vars, ", ")), nil
}

// dropInitVM removes the initialization VM, stopping it first if it still
// runs (a failure before the graceful stop).
func (s *Server) dropInitVM(v *vm.VM) {
	ctx, cancel := context.WithTimeout(context.Background(), dbInitStopTimeout)
	defer cancel()
	if st := v.GetState(); st != vm.StateStopped && st != vm.StateCreated {
		if err := s.mgr.Kill(ctx, v.ID); err != nil {
			slog.Warn("initialization: kill the vm", "vm_id", v.ID, "err", err)
		}
		select {
		case <-v.Done():
		case <-ctx.Done():
		}
	}
	if err := s.mgr.RemoveVM(ctx, v); err != nil {
		slog.Warn("initialization: remove the vm", "vm_id", v.ID, "err", err)
	}
}

// freeLocalPort returns a TCP port free on 127.0.0.1 now.
func freeLocalPort(ctx context.Context) (uint16, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find a free port: %w", err)
	}
	defer func() { _ = l.Close() }()
	return uint16(l.Addr().(*net.TCPAddr).Port), nil //nolint:gosec,forcetypeassert // G115: a TCP port; a tcp listener's address.
}
