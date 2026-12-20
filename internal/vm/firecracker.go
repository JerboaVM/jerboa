//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AitorConS/jerboa/internal/hypervisor"
	"github.com/AitorConS/jerboa/internal/snapshot"
)

// FCOption configures a FirecrackerManager.
type FCOption func(*FirecrackerManager)

// WithFCSecurity supplies the macOS VMM's security JSON object, which then
// states every outbound permission: nothing is added to it but the published
// ports of each VM. Without it guests reach public addresses (see
// defaultFCPolicy).
func WithFCSecurity(data []byte) FCOption {
	return func(m *FirecrackerManager) { m.fcSecurity = append([]byte(nil), data...) }
}

// WithFCDefaultDNS names the resolver ("ip:port") macOS guests use when no
// security object was supplied; empty leaves them without external DNS.
func WithFCDefaultDNS(upstream string) FCOption {
	return func(m *FirecrackerManager) { m.fcDefaultDNS = upstream }
}

// WithFCStore injects a custom Store implementation.
func WithFCStore(s Store) FCOption {
	return func(m *FirecrackerManager) { m.store = s }
}

// WithFCCommandFunc injects a custom command builder (for tests).
func WithFCCommandFunc(fn CommandFunc) FCOption {
	return func(m *FirecrackerManager) { m.mkCmd = fn }
}

// WithFCMetrics injects a sink for VM lifecycle counters (auto-restarts, errors).
func WithFCMetrics(s MetricsSink) FCOption {
	return func(m *FirecrackerManager) { m.metrics = s }
}

// WithFCMetricsDir makes each Linux Firecracker VM write its device metrics
// (per-drive bytes, operations, flushes and latency aggregates) as JSON lines
// to <dir>/fc-<id>-metrics.json for storage profiling. Empty disables it.
// Firecracker flushes metrics periodically and on the FlushMetrics action.
func WithFCMetricsDir(dir string) FCOption {
	return func(m *FirecrackerManager) { m.metricsDir = dir }
}

// WithFCTrustedImages lets VM starts skip re-hashing store disks that the
// image store has already verified.
func WithFCTrustedImages(fn TrustedImageFunc) FCOption {
	return func(m *FirecrackerManager) { m.trustedImage = fn }
}

// WithFCDiskDir sets the directory for per-VM private root disks. It should be
// on the same filesystem as the image store so disks can be cloned instead of
// copied. Empty uses the system temp dir.
func WithFCDiskDir(dir string) FCOption {
	return func(m *FirecrackerManager) { m.diskDir = dir }
}

// FirecrackerManager implements Manager by spawning one Spark process per VM,
// configured through Spark's Firecracker-compatible REST API on a per-VM Unix
// socket. It is the only VM manager, on Linux (KVM), macOS (HVF) and Windows
// (WHP).
//
//   - Guest networks are the daemon's userspace switch: a port map needs a
//     NetworkName and is published by the userspace forwarder.
//   - DiskIOPS / DiskBPS map to the root drive's token bucket rate limiter.
type FirecrackerManager struct {
	nativeNetworkHost
	trustedImage TrustedImageFunc
	store        Store
	fcBin        string
	// kernelImage is the Rust kernel every VM boots.
	kernelImage  string
	fcSecurity   json.RawMessage
	fcDefaultDNS string
	// noPeerControl records that the VMM rejected security.unix_control
	// (an older build); direct VM-to-VM links are then never offered to it.
	noPeerControl atomic.Bool
	// fcCaps is what the VMM declared it can run, asked once.
	fcCapsOnce sync.Once
	fcCaps     any
	// peerControlOK records that the VMM accepted a config offering it.
	peerControlOK atomic.Bool
	mkCmd         CommandFunc
	hchecker      *HealthChecker
	// Platform hooks for the VMM control and runtime paths.
	vmSockPath        func(id string) string                                        // socket path as seen by the firecracker process
	cfgPathForProcess func(path string) string                                      // translates config file path for the FC process
	shutdownAPI       func(path string) error                                       // asks the guest to power down
	shutdownPath      func(id string) string                                        // endpoint handed to shutdownAPI
	signalAPI         func(ctx context.Context, path string, sig GuestSignal) error // passes a signal to the guest program
	countVMMs         func(supervisorPID int) (int, bool)                           // counts the VMM processes under a supervisor
	vmmLogPath        func(id string) string                                        // path for Firecracker's --log-path arg
	readVMMLog        func(path string) ([]byte, error)                             // reads the VMM log
	shutdownGrace     time.Duration                                                 // outer bound after requesting guest shutdown
	metrics           MetricsSink
	diskDir           string
	metricsDir        string
	// applyLimits applies the requested CPU/memory limits to the running VMM
	// (on Linux it checks the process started in the cgroup prepareLimits
	// made), returning an error the caller turns into a failed Start.
	// Defaults to defaultApplyLimits; tests override it.
	applyLimits func(v *VM, pid int) error
	// prepareLimits readies the limits before the VMM starts (on Linux, the
	// cgroup the process is started in) and returns a function to call once
	// it has. Defaults to defaultPrepareLimits; tests override it.
	prepareLimits func(v *VM, cmd *exec.Cmd) (func(), error)
	// claims coordinates snapshot create/restore with stop, kill, remove and
	// automatic restart; snapshots is nil when the snapshot store is disabled.
	claims    lifecycleClaims
	snapshots *snapshot.Store
}

// NewFirecrackerManager returns a FirecrackerManager.
// fcBin is the path to the firecracker binary.
// kernelImage is the path to the Rust kernel, an ELF that Spark loads.
func NewFirecrackerManager(fcBin, kernelImage string, opts ...FCOption) *FirecrackerManager {
	m := &FirecrackerManager{
		store:             NewMemoryStore(),
		fcBin:             fcBin,
		kernelImage:       kernelImage,
		mkCmd:             defaultCommandFunc,
		hchecker:          NewHealthChecker(),
		vmSockPath:        nativeFCSocketPath,
		cfgPathForProcess: func(p string) string { return p },
		shutdownAPI:       nativeFCShutdown,
		signalAPI:         nativeFCSignal,
		countVMMs:         vmmChildCount,
		// Spark raises a power button, which the guest handles.
		shutdownPath:  nativeFCSocketPath,
		vmmLogPath:    func(id string) string { return filepath.Join(runtimeDirPath(), "fc-"+id+"-vmm.log") },
		readVMMLog:    os.ReadFile,
		shutdownGrace: nativeFCStopGracePeriod,
		applyLimits:   defaultApplyLimits,
		prepareLimits: defaultPrepareLimits,
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Store returns the underlying Store.
func (m *FirecrackerManager) Store() Store { return m.store }

// Create registers a new VM with the given config.
func (m *FirecrackerManager) Create(_ context.Context, cfg Config) (*VM, error) {
	if err := validateVMConfig(cfg); err != nil {
		return nil, fmt.Errorf("create VM: %w", err)
	}
	v, err := m.store.Create(cfg)
	if err != nil {
		return nil, fmt.Errorf("create VM: %w", err)
	}
	return v, nil
}

// Start writes a Firecracker config file and launches the firecracker process.
// The VM boots immediately upon process start (no separate InstanceStart call needed).
func (m *FirecrackerManager) Start(ctx context.Context, id string) error {
	v, release, err := m.claimVM(id, "start")
	if err != nil {
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	defer release()
	return m.startClaimed(ctx, id, v)
}

// startClaimed starts v, on which the caller holds a lifecycle claim; id is
// how the caller named it, for errors.
func (m *FirecrackerManager) startClaimed(ctx context.Context, id string, v *VM) error {
	if err := m.validateFCPlatform(v.Cfg); err != nil {
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	// The API and vsock sockets, the config file and the VMM log live in the
	// private runtime dir; without one the VM is not started.
	if _, err := vmRuntimeDir(); err != nil {
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	if err := v.transition(StateStarting); err != nil {
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	// Recorded before the VMM is launched: a daemon that dies between the
	// launch and the record of its pid below leaves a VM that is starting
	// with no pid, whose VMM the next daemon looks for by its socket and
	// ends. A VM still recorded as created would be left with a VMM nothing
	// knows of.
	if err := m.store.Save(v); err != nil {
		_ = v.transition(StateStopped)
		return fmt.Errorf("start VM %s: record start: %w", id, err)
	}
	// failStart records a start that failed before any VMM was launched as
	// stopped, so the store does not keep the starting record written above.
	// A save that fails here leaves that record; the next daemon finds no
	// VMM for it and marks the VM stopped, so the error is only logged.
	failStart := func() {
		_ = v.transition(StateStopped)
		if err := m.store.Save(v); err != nil {
			slog.Warn("vm: record a start that failed before launch", "vm_id", id, "err", err)
		}
	}

	// Boot off a private per-VM clone of the base image. Firecracker opens the
	// root drive read-write with no copy-on-write, so pointing several VMs at the
	// shared store image would corrupt it; the clone gives each VM ephemeral
	// scratch space and leaves the base pristine. Attached volumes stay shared
	// and persistent — only the rootfs is cloned.
	rootfs := m.rootfsPath(id)
	if err := prepareBootDiskOwned(rootfs, v.Cfg.ImagePath, v.Cfg.ImageOwner, v.Cfg.ImageDigest, v.Cfg.MinDiskSize, m.trustedImage); err != nil {
		failStart()
		return fmt.Errorf("start VM %s: copy rootfs: %w", id, err)
	}

	cleanup, err := m.prepareFCHost(v)
	if err != nil {
		failStart()
		_ = os.Remove(rootfs)
		return fmt.Errorf("host network: %w", err)
	}
	hostOwned := true
	defer func() {
		if hostOwned && cleanup != nil {
			cleanup()
		}
	}()
	sockPath := m.vmSockPath(id)
	// A daemon that crashed may have left this VM's socket behind, and a
	// VMM cannot bind over it. The path is the VM's own, in the private
	// runtime dir, and the start claim keeps any other user of it away.
	_ = os.Remove(sockPath)
	cfgPath, err := m.writeNativeFCConfig(id, v.Cfg, rootfs)
	if err != nil {
		failStart()
		_ = os.Remove(rootfs)
		return fmt.Errorf("start VM %s: write config: %w", id, err)
	}
	configOwned := true
	defer func() {
		if configOwned {
			cleanupFCConfig(cfgPath)
		}
	}()

	// Spark writes its diagnostics to stderr, which joins the console below.
	vmmLog := m.vmmLogPath(id)
	if err := m.preflightFCConfig(ctx, v.Cfg, cfgPath); err != nil {
		failStart()
		_ = os.Remove(rootfs)
		_ = os.Remove(vmmLog)
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	cmd := m.mkCmd(vmmContext(ctx), m.fcBin, "--api-sock", sockPath, "--config-file", cfgPath)
	detachVMM(cmd)
	if err := setVMMTempDir(cmd); err != nil {
		failStart()
		_ = os.Remove(rootfs)
		_ = os.Remove(vmmLog)
		return fmt.Errorf("start VM %s: %w", id, err)
	}

	console, err := openConsole(id)
	if err != nil {
		failStart()
		_ = os.Remove(rootfs)
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	launched := false
	defer func() {
		if !launched {
			console.abandon()
		}
	}()
	var consoleOut io.Writer = &v.logBuf
	if v.Cfg.Attach {
		// Never blocks: the VM is reaped whether or not anyone reads its console.
		pipe := newAttachPipe()
		v.mu.Lock()
		v.logPipeReader = pipe
		v.logPipeWriter = pipe
		v.mu.Unlock()
		consoleOut = io.MultiWriter(&v.logBuf, pipe)
	}
	cmd.Stdout = console.w
	cmd.Stderr = console.w

	limited := v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0
	if limited {
		started, err := m.prepareLimits(v, cmd)
		if err != nil {
			failStart()
			_ = os.Remove(rootfs)
			return fmt.Errorf("start VM %s: %w", id, err)
		}
		defer started()
	}
	if err := cmd.Start(); err != nil {
		if limited {
			releaseLimits(v)
		}
		failStart()
		_ = os.Remove(cfgPath)
		_ = os.Remove(rootfs)
		return fmt.Errorf("start VM %s: launch: %w", id, err)
	}
	configOwned = false
	hostOwned = false
	launched = true
	console.launched(v, consoleOut)
	exit := watchFCExit(cmd)

	now := time.Now()
	v.mu.Lock()
	v.proc = &osProcess{cmd.Process}
	v.pid = cmd.Process.Pid
	v.StartedAt = &now
	v.mu.Unlock()

	// Wire per-VM runtime stats from the firecracker process PID + tap device,
	// same as the QEMU backend. Without this the VM reported the "fallback"
	// source with zero CPU/mem/net counters.
	if newStatsCollector != nil {
		collector := newStatsCollector(cmd.Process.Pid, v)
		v.SetStatsProvider(collector.Collect)
	}

	// abort tears down a process whose post-launch setup failed, before the VM is
	// committed as a monitored "running" instance. It reuses the normal monitor
	// with explicit-stop set so teardown (tap, temp files) and restart-suppression
	// match a clean stop; the failure is returned to the caller, not swallowed.
	// The monitor runs to completion before Start returns: the VM is then
	// stopped, so the caller can remove it (run --rm, or the cleanup of a failed
	// run). The process was killed, so the wait is short; an explicit stop never
	// restarts.
	abort := func() {
		v.SetExplicitStop()
		_ = cmd.Process.Kill()
		m.monitor(v, cmd, exit, sockPath, cfgPath, vmmLog, rootfs)
	}
	// The VMM outlives a daemon that dies while it boots. Recording its pid
	// now, while the VM is still starting, lets the next daemon start adopt
	// it (or find it gone) instead of leaving a process nothing knows of.
	if err := m.store.Save(v); err != nil {
		abort()
		return fmt.Errorf("start VM %s: record starting state: %w", id, err)
	}
	if err := awaitFCReady(ctx, sockPath, exit); err != nil {
		// Before abort: the monitor deletes the config the VMM is asked about.
		err = m.explainFCStart(ctx, cfgPath, err)
		abort()
		return fmt.Errorf("start VM %s: %w", id, err)
	}

	// Resource limits are applied only when explicitly requested. If they cannot
	// be honored the run FAILS rather than launching a VM without the isolation
	// the user asked for.
	if v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0 {
		if err := m.applyLimits(v, cmd.Process.Pid); err != nil {
			abort()
			return fmt.Errorf("start VM %s: %w", id, err)
		}
	}

	if err := v.transition(StateRunning); err != nil {
		// Tear down through monitor like the other post-launch failures: a bare
		// Kill would leave cmd.Wait unrun (zombie) and leak the rootfs copy, the
		// config file, the VMM log, the API socket, and the tap device.
		abort()
		return fmt.Errorf("start VM %s: %w", id, err)
	}
	// A running VM the registry has no record of is an orphan after the next
	// daemon start: nothing would know its process, tap or disk. If the state
	// cannot be written (a full disk), the start fails and the process goes.
	if err := m.store.Save(v); err != nil {
		abort()
		return fmt.Errorf("start VM %s: record running state: %w", id, err)
	}

	prepareNativeFCHealth(v)
	m.hchecker.Start(ctx, v)
	go m.monitor(v, cmd, exit, sockPath, cfgPath, vmmLog, rootfs)
	// Watch the boot log for a volume that fails to mount, so the silent
	// data-loss case surfaces as a visible warning instead of vanishing writes.
	if paths := volumeGuestPaths(v.Cfg.Volumes); len(paths) > 0 {
		go watchVolumeMounts(ctx, v, paths)
	}
	return nil
}

// Stop asks the guest to power down and waits up to shutdownGrace for the VMM to
// exit, then kills it. A guest that cannot take the request (a kernel without
// the vsock power-down handler, or one that has not brought vsock up yet) gets
// SIGTERM to the VMM instead, as before.
func (m *FirecrackerManager) Stop(ctx context.Context, id string) error {
	v, release, err := m.claimVM(id, "stop")
	if err != nil {
		return fmt.Errorf("stop VM %s: %w", id, err)
	}
	defer release()
	// Stopping an already-stopped VM is a no-op (idempotent), like `docker stop`.
	if v.GetState() == StateStopped {
		return nil
	}
	progress, err := m.beginStopping(v)
	if err != nil {
		return fmt.Errorf("stop VM %s: %w", id, err)
	}
	if progress == stopDone {
		return nil
	}

	v.mu.RLock()
	proc := v.proc
	done := v.done
	v.mu.RUnlock()
	if proc == nil {
		return nil
	}
	if progress == stopUnderway {
		// An earlier stop or kill already asked the VMM to exit: wait for
		// that exit, within the same grace, instead of asking again.
		select {
		case <-done:
			return nil
		case <-time.After(m.shutdownGrace):
		case <-ctx.Done():
		}
		if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("stop VM %s: kill after grace: %w", id, err)
		}
		m.awaitStopped(ctx, v, done)
		return nil
	}

	// Ask the guest to shut down: Spark raises a power button, on which the
	// kernel signals the program, waits for it and settles its disks before
	// powering off. If the guest cannot take the request, terminate the VMM directly instead
	// of waiting out the grace period: the root disk is a per-VM clone
	// discarded on exit, and volume writes the guest already flushed are on
	// host storage (volumes default to cache_type Writeback).
	//
	// id may be a name or ID prefix; the endpoint is named after the resolved ID.
	if err := m.shutdownAPI(m.shutdownPath(v.ID)); err != nil {
		slog.Info(vmmName+" stop: guest did not accept the shutdown request, terminating the VMM", "vm_id", v.ID, "err", err)
		if sigErr := proc.signal(syscall.SIGTERM); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
			_ = proc.kill()
			m.awaitStopped(ctx, v, done)
			return nil
		}
	}

	select {
	case <-done:
		return nil
	case <-time.After(m.shutdownGrace):
	case <-ctx.Done():
	}
	if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop VM %s: kill after grace: %w", id, err)
	}
	m.awaitStopped(ctx, v, done)
	return nil
}

// Kill immediately terminates the firecracker process.
func (m *FirecrackerManager) Kill(ctx context.Context, id string) error {
	v, release, err := m.claimVM(id, "kill")
	if err != nil {
		return fmt.Errorf("kill VM %s: %w", id, err)
	}
	defer release()
	// Killing an already-stopped VM is a no-op (idempotent).
	if v.GetState() == StateStopped {
		return nil
	}
	progress, err := m.beginStopping(v)
	if err != nil {
		return fmt.Errorf("kill VM %s: %w", id, err)
	}
	if progress == stopDone {
		return nil
	}

	v.mu.RLock()
	proc := v.proc
	done := v.done
	v.mu.RUnlock()
	if proc != nil {
		if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("kill VM %s: %w", id, err)
		}
		m.awaitStopped(ctx, v, done)
	}
	return nil
}

// stoppedWait bounds how long a stop or kill that killed the VMM waits for
// the monitor to see the exit, tear down the VM's network, cgroup and files,
// and mark it stopped (about a second on Linux). A monitor that takes longer
// leaves the VM stopping, as before, and the caller is not held up for good.
const stoppedWait = 30 * time.Second

// awaitStopped waits, after the VMM was killed, until v is stopped (done is
// v's done channel of that run), so that stop and stop --force return with
// the VM stopped and a rm that follows finds it so.
func (m *FirecrackerManager) awaitStopped(ctx context.Context, v *VM, done <-chan struct{}) {
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(stoppedWait):
		slog.Warn(vmmName+" stop: the VMM was killed but the VM is not stopped yet", "vm_id", v.ID, "waited", stoppedWait)
	}
}

// stopProgress is what beginStopping found.
type stopProgress int

const (
	// stopStarted: v was running and is stopping now; the caller stops it.
	stopStarted stopProgress = iota
	// stopUnderway: an earlier stop or kill is stopping v already.
	stopUnderway
	// stopDone: v stopped before the caller got to it.
	stopDone
)

// beginStopping moves v to stopping for a stop or kill holding its claim.
// Stop and Kill release the claim once the VMM has been asked to exit, but
// v stays stopping until the monitor sees that exit; a stop or kill that
// claims v in between finds it stopping already, and the monitor may also
// mark it stopped after the caller last looked. Both are reported instead
// of failing on the transition: a state that has moved past running only
// moves on to stopped while the caller holds the claim.
func (m *FirecrackerManager) beginStopping(v *VM) (stopProgress, error) {
	if err := v.transition(StateStopping); err != nil {
		switch v.GetState() {
		case StateStopping:
			return stopUnderway, nil
		case StateStopped:
			return stopDone, nil
		}
		return stopStarted, err
	}
	_ = m.store.Save(v)
	m.hchecker.Stop(v.ID)
	v.mu.Lock()
	v.explicitStop = true
	v.stopRequested = true
	v.mu.Unlock()
	return stopStarted, nil
}

// Signal sends sig to the VM's program. SIGKILL kills the VMM at once, and
// SIGTERM and SIGINT stop the VM in order (the guest signals its program,
// waits for it and settles its disks), with Stop's claim, grace and
// fallback. Every other signal is passed to the program through the VMM;
// the VM keeps running while the program does (a signal the program does
// not handle can end it, and the VM with it). A VM that is not
// running has no program to signal, and that is an error.
func (m *FirecrackerManager) Signal(ctx context.Context, id string, sig GuestSignal) error {
	v, err := m.store.Resolve(id)
	if err != nil {
		return fmt.Errorf("signal VM %s: %w", id, err)
	}
	if st := v.GetState(); st != StateRunning {
		// A VM another operation holds (a snapshot restore) is busy rather
		// than stopped: say so, as Stop and Kill do.
		_, release, err := m.claimVM(id, "signal")
		if err != nil {
			return fmt.Errorf("signal VM %s: %w", id, err)
		}
		release()
		return fmt.Errorf("signal VM %s: %w: vm is %s", id, ErrNotRunning, st)
	}
	switch sig {
	case SigKILL:
		return m.Kill(ctx, id)
	case SigTERM, SigINT:
		return m.Stop(ctx, id)
	}
	if err := m.signalAPI(ctx, m.shutdownPath(v.ID), sig); err != nil {
		return fmt.Errorf("signal VM %s: send %s: %w", id, sig, err)
	}
	return nil
}

// ErrNotRunning is returned for an operation that needs a running VM.
var ErrNotRunning = errors.New("vm is not running")

// Remove deletes a stopped VM from the registry.
func (m *FirecrackerManager) Remove(_ context.Context, id string) error {
	v, release, err := m.claimVM(id, "remove")
	if err != nil {
		return fmt.Errorf("remove VM %s: %w", id, err)
	}
	defer release()
	return m.removeClaimed(id, v)
}

// RemoveVM deletes v only while it is still the registration under v.ID.
func (m *FirecrackerManager) RemoveVM(_ context.Context, v *VM) error {
	release, err := m.claimExact(v, "remove")
	if err != nil {
		return fmt.Errorf("remove VM %s: %w", v.ID, err)
	}
	defer release()
	return m.removeClaimed(v.ID, v)
}

// removeClaimed removes v, on which the caller holds the remove claim.
func (m *FirecrackerManager) removeClaimed(id string, v *VM) error {
	if st := v.GetState(); st != StateStopped && st != StateCreated {
		return fmt.Errorf("remove VM %s: vm is %s, must be stopped first", id, st)
	}
	m.hchecker.Stop(v.ID)
	if err := m.store.Remove(v.ID); err != nil {
		return fmt.Errorf("remove VM %s: %w", id, err)
	}
	return nil
}

// Get returns the VM with the given id, name, or ID prefix.
func (m *FirecrackerManager) Get(id string) (*VM, error) {
	v, err := m.store.Resolve(id)
	if err != nil {
		return nil, fmt.Errorf("get VM %s: %w", id, err)
	}
	return v, nil
}

// List returns all registered VMs.
func (m *FirecrackerManager) List() []*VM {
	return m.store.List()
}

// Preserve supervisor failures even after the guest has emitted normal output.
// The attached stream must receive the diagnostic before its writer closes.
func recordFCExit(log io.Writer, attached io.Writer, err error) {
	if err == nil {
		return
	}
	message := fmt.Sprintf("["+vmmName+" error] %v\n", err)
	_, _ = io.WriteString(log, message)
	if attached != nil {
		_, _ = io.WriteString(attached, message)
	}
}

// recordStopRequested ends the console of a VM someone stopped with the stop
// notice, so the status the program ended with (143 for a program that does
// not handle SIGTERM) is read as the stop rather than as a failure. The
// attached stream gets it too, before its writer closes.
func recordStopRequested(log io.Writer, attached io.Writer) {
	message := hypervisor.StopNotice + "\n"
	_, _ = io.WriteString(log, message)
	if attached != nil {
		_, _ = io.WriteString(attached, message)
	}
}

// fcExit is the VMM process's exit. It is waited for once, when the process
// starts, so that both the wait for the guest to boot and the monitor see it.
type fcExit struct {
	done chan struct{}
	err  error // valid once done is closed
}

func watchFCExit(cmd *exec.Cmd) *fcExit {
	e := &fcExit{done: make(chan struct{})}
	go func() {
		e.err = cmd.Wait()
		close(e.done)
	}()
	return e
}

func (m *FirecrackerManager) monitor(v *VM, cmd *exec.Cmd, exit *fcExit, sockPath, cfgPath, vmmLog, rootfs string) {
	defer recoverGoroutine(vmmName+" monitor", v.ID)
	exitErr := waitFCProcess(cmd, exit, sockPath, m.countVMMs)
	// What the VMM wrote before it exited comes before what the daemon
	// adds about its end.
	v.finishConsole()
	failure := exitErr
	now := time.Now()
	v.mu.Lock()
	explicitStop := v.explicitStop
	stopRequested := v.stopRequested
	var logWriter io.Writer
	if v.logPipeWriter != nil {
		logWriter = v.logPipeWriter
	}
	v.mu.Unlock()
	switch {
	case stopRequested:
		recordStopRequested(&v.logBuf, logWriter)
	case !explicitStop:
		recordFCExit(&v.logBuf, logWriter, exitErr)
	}
	v.mu.Lock()
	v.StoppedAt = &now
	if v.logPipeWriter != nil {
		if explicitStop {
			_ = v.logPipeWriter.Close()
		} else {
			_ = v.logPipeWriter.CloseWithError(failure)
		}
	}
	v.mu.Unlock()

	// If the VM died with no serial output (e.g. Firecracker couldn't start the
	// microVM), surface the VMM log so `jerboa logs` shows the actual error.
	if exitErr != nil && len(v.logBuf.Bytes()) == 0 {
		if data, err := m.readVMMLog(vmmLog); err == nil && len(data) > 0 {
			_, _ = v.logBuf.Write([]byte("[" + vmmName + " error]\n"))
			_, _ = v.logBuf.Write(data)
		}
	}

	v.mu.Lock()
	cleanup := v.hostCleanup
	v.hostCleanup = nil
	v.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	// The VMM has been reaped: its cgroup is empty and goes too. A restart
	// creates it again.
	releaseLimits(v)
	_ = os.Remove(sockPath)
	cleanupFCConfig(cfgPath)
	// A supervisor that was killed could not remove its own workspace.
	removeSparkWorkspaces(cmd.Process.Pid)
	_ = os.Remove(vmmLog)
	_ = os.Remove(rootfs)

	record := func() {
		// A stopped VM has no health: the last probe's answer is not current.
		m.hchecker.Stop(v.ID)
		v.SetHealthStatus("")
		if err := m.store.Save(v); err != nil {
			// Not fatal: the next daemon start finds the process gone and marks
			// the VM stopped. Until then the registry on disk says it runs.
			slog.Warn("monitor: record stopped state", "vm_id", v.ID, "err", err)
		}
	}
	if err := v.stopAndRecord(record); err != nil {
		slog.Debug(vmmName+" monitor: transition to stopped", "vm_id", v.ID, "err", err)
		record()
	}

	if explicitStop {
		return
	}
	if v.Cfg.Restart.Policy == RestartNever || v.Cfg.Restart.Policy == "" {
		return
	}
	// Spark reports the guest's own exit code, so a failure is any exit that
	// is not a clean guest exit(0).
	shouldRestart := v.Cfg.Restart.Policy == RestartAlways ||
		(v.Cfg.Restart.Policy == RestartOnFailure && failure != nil)
	if !shouldRestart {
		return
	}
	if max := v.Cfg.Restart.MaxRetries; max > 0 {
		v.mu.RLock()
		count := v.RestartCount
		v.mu.RUnlock()
		if count >= max {
			slog.Info(vmmName+" monitor: max retries reached", "vm_id", v.ID, "retries", count)
			return
		}
	}
	// Visible to snapshot restore during the backoff so a restore cannot race
	// the replacement for the same IP and name.
	m.claims.setRestartPending(v.ID, true)
	go m.restartVM(v)
}

func (m *FirecrackerManager) restartVM(old *VM) {
	old.mu.RLock()
	restartCount := old.RestartCount
	old.mu.RUnlock()

	backoff := restartBackoff(restartCount)
	slog.Info(vmmName+" monitor: restarting vm", "vm_id", old.ID, "attempt", restartCount+1, "backoff", backoff)
	time.Sleep(backoff)

	defer m.claims.setRestartPending(old.ID, false)
	_, release, err := m.claimVM(old.ID, opRestart)
	if err != nil {
		slog.Info(vmmName+" monitor: restart skipped", "vm_id", old.ID, "err", err)
		return
	}
	defer release()
	if st := old.GetState(); st != StateStopped {
		slog.Info(vmmName+" monitor: restart skipped; vm is no longer stopped", "vm_id", old.ID, "state", st)
		return
	}

	if m.metrics != nil {
		m.metrics.RecordRestart()
	}

	// The VM restarts as itself, keeping its ID, name, console log and
	// compose ownership, as a container does: only what belongs to one run
	// (the process, the done channel, an attach session) is renewed.
	if err := old.beginRestart(); err != nil {
		slog.Info(vmmName+" monitor: restart skipped", "vm_id", old.ID, "err", err)
		return
	}
	old.mu.Lock()
	old.RestartCount = restartCount + 1
	old.mu.Unlock()
	if err := m.startClaimed(context.Background(), old.ID, old); err != nil {
		// A start that failed before it got the VM to starting leaves it
		// created, with nothing to run or stop it: it goes back to stopped,
		// where the user sees the crash it never recovered from.
		if old.abandonRestart() {
			if serr := m.store.Save(old); serr != nil {
				slog.Warn(vmmName+" monitor: record a failed restart", "vm_id", old.ID, "err", serr)
			}
		}
		slog.Error(vmmName+" monitor: failed to restart vm", "vm_id", old.ID, "err", err)
		if m.metrics != nil {
			m.metrics.RecordError()
		}
		return
	}
	slog.Info(vmmName+" monitor: vm restarted", "vm_id", old.ID, "attempt", restartCount+1)
}

// guestMACFromIP derives a stable, locally-administered unicast MAC from a
// guest IPv4 address (e.g. 10.100.0.6 -> "AA:FC:0A:64:00:06"). The AA:FC prefix
// is locally administered (matching ops' convention); the four IPv4 octets keep
// it unique per VM. Falls back to a fixed MAC if the IP cannot be parsed.
func guestMACFromIP(ip string) string {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return "AA:FC:00:00:00:01"
	}
	octets := make([]int, 4)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return "AA:FC:00:00:00:01"
		}
		octets[i] = n
	}
	return fmt.Sprintf("AA:FC:%02X:%02X:%02X:%02X", octets[0], octets[1], octets[2], octets[3])
}

// parseMiB converts a memory size ("256M", "1G", "2GiB", "512", in MiB
// without a unit) to MiB: every spelling memoryRe accepts. The error is
// for the user, who wrote the size with --memory or in [run].
func parseMiB(mem string) (int, error) {
	mem = strings.TrimSpace(mem)
	if mem == "" {
		return 128, nil
	}
	bad := fmt.Errorf("memory %q is not a size like 256M or 1G", mem)
	digits := strings.TrimRightFunc(mem, func(r rune) bool { return r < '0' || r > '9' })
	unit := strings.ToUpper(mem[len(digits):])
	unit = strings.TrimSuffix(strings.TrimSuffix(unit, "B"), "I")
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 {
		return 0, bad
	}
	// No VM has a million of any unit: bounding n keeps the shifts below
	// from overflowing.
	if n > 1<<20 {
		return 0, fmt.Errorf("memory %q is too large", mem)
	}
	var kib int64
	switch unit {
	case "":
		return int(n), nil
	case "K":
		kib = n
	case "M":
		kib = n << 10
	case "G":
		kib = n << 20
	case "T":
		kib = n << 30
	default:
		return 0, bad
	}
	if kib < 1024 {
		return 0, fmt.Errorf("memory %q is less than 1 MiB", mem)
	}
	return int(kib >> 10), nil
}

// rootfsPath returns the per-VM ephemeral root disk path. Spark has no
// copy-on-write disk, so each VM boots off a private clone of
// the base image instead of the shared store image. This keeps the base image
// pristine and lets several VMs run from the same image at once without both
// guests writing to the same backing file (silent filesystem corruption).
func (m *FirecrackerManager) rootfsPath(id string) string {
	return filepath.Join(bootDiskDir(m.diskDir), fcRootfsPrefix+id+fcRootfsSuffix)
}

// fcDrive is a drive in Spark's config, whose schema rejects unknown fields.
type fcDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}
