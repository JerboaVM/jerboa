//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ErrInvalidTransition is returned by (*VM).transition when the requested state
// edge is not allowed. It is a sentinel so callers and tests can classify an
// illegal transition with errors.Is instead of matching on message text.
var ErrInvalidTransition = errors.New("invalid transition")

// State represents a VM lifecycle state.
type State string

const (
	// StateCreated is the initial state after registration.
	StateCreated State = "created"
	// StateStarting means the QEMU process is being launched.
	StateStarting State = "starting"
	// StateRunning means the QEMU process is alive.
	StateRunning State = "running"
	// StateStopping means a kill signal has been sent.
	StateStopping State = "stopping"
	// StateStopped means the QEMU process has exited.
	StateStopped State = "stopped"
	// StateRestoring means a stopped VM is being restored in place from a
	// snapshot. It is persisted so daemon recovery can finish or roll back.
	StateRestoring State = "restoring"
)

// validTransitions defines the allowed state machine edges. Stopped→restoring
// is only taken by (*VM).beginRestore, which also renews the done channel.
var validTransitions = map[State][]State{
	StateCreated:   {StateStarting},
	StateStarting:  {StateRunning, StateStopped},
	StateRunning:   {StateStopping, StateStopped},
	StateStopping:  {StateStopped},
	StateStopped:   {StateRestoring},
	StateRestoring: {StateRunning, StateStopped},
}

// VolumeMount describes a volume attached to a VM.
// SharedFolder is a host directory the VM sees live, over virtio-9p: what
// either side changes, the other sees at once. The guest writes as the user
// the daemon runs as.
type SharedFolder struct {
	// HostPath is the absolute, resolved path of the directory.
	HostPath string
	// GuestPath is where the guest mounts it.
	GuestPath string
	ReadOnly  bool
}

type VolumeMount struct {
	// DiskPath is the absolute path to the raw disk image on the host.
	DiskPath string
	// GuestPath is the mount point inside the VM. The hypervisor passes
	// "Label:GuestPath" to the guest kernel (QEMU fw_cfg opt/uni/mounts or
	// Firecracker boot args) so the volume is mounted there.
	GuestPath string
	// ReadOnly marks the volume as read-only.
	ReadOnly bool
	// Label is the volume's TFS filesystem label, used by the guest kernel's
	// volume_match to bind this disk to GuestPath. Empty volumes are skipped
	// for mount injection (attached as a bare block device only).
	Label string
}

// Name is the name of the volume in the store, which keeps each volume's
// disk in a directory of that name.
func (v VolumeMount) Name() string { return filepath.Base(filepath.Dir(v.DiskPath)) }

// HealthStatus represents the result of a health check probe.
type HealthStatus string

const (
	// HealthHealthy means the probe succeeded.
	HealthHealthy HealthStatus = "healthy"
	// HealthUnhealthy means the probe failed.
	HealthUnhealthy HealthStatus = "unhealthy"
	// HealthStarting means the VM is within the grace period and not yet probed.
	HealthStarting HealthStatus = "starting"
	// HealthUnknown means no health check is configured.
	HealthUnknown HealthStatus = "unknown"
)

// RestartPolicy determines when a VM is automatically restarted after exiting.
type RestartPolicy string

const (
	// RestartNever means the VM is never automatically restarted.
	RestartNever RestartPolicy = "never"
	// RestartOnFailure means the VM is restarted only if it exits with a non-zero
	// exit code (crash).
	RestartOnFailure RestartPolicy = "on-failure"
	// RestartAlways means the VM is always restarted regardless of exit status,
	// unless explicitly stopped.
	RestartAlways RestartPolicy = "always"
)

// RestartConfig controls automatic VM restart behavior.
type RestartConfig struct {
	// Policy is the restart policy: "never", "on-failure", or "always".
	Policy RestartPolicy
	// MaxRetries is the maximum number of restart attempts. 0 means unlimited.
	MaxRetries int
}

// HealthCheckConfig defines how to probe a VM for liveness.
type HealthCheckConfig struct {
	// Type is "tcp" or "http". For HTTP, a GET request is made to Path.
	Type string
	// Port is the guest port to probe.
	Port int
	// Path is the HTTP path (only used when Type is "http").
	Path string
	// Interval between probes. Defaults to 10s if zero.
	Interval time.Duration
	// Timeout per probe. Defaults to 3s if zero.
	Timeout time.Duration
	// Retries is the number of consecutive failures before marking unhealthy.
	// Defaults to 3 if zero.
	Retries int
}

// Config holds the parameters used to create a VM.
type Config struct {
	EmulateX86   bool `json:"emulate_x86,omitempty"`
	nativeSocket string
	nativeMAC    string
	// nativeControl is the peer control socket for direct VM-to-VM links;
	// empty when the network does not offer them.
	nativeControl string
	Architecture  string `json:"architecture,omitempty"`
	ImageDigest   string `json:"image_digest,omitempty"`
	// MinDiskSize is the size in bytes the private boot disk is extended to
	// when the image's disk is smaller (the image's disk_size).
	MinDiskSize int64 `json:"min_disk_size,omitempty"`
	// ImageKernel is the kernel the image was built for: imageKernelJerboa,
	// the Rust kernel. "" is the C kernel's, which a VM created before it was
	// removed still records, and which is refused at start.
	ImageKernel string `json:"image_kernel,omitempty"`
	// ImagePath is the raw disk image containing the kernel and application.
	ImagePath string
	// ImageOwner, when set, is the local user a client-supplied ImagePath
	// was accepted for. Every start opens the path afresh without following
	// a final symlink, checks that the open file is a regular file that user
	// still owns, and copies the boot disk from that open file.
	ImageOwner *uint32 `json:"image_owner,omitempty"`
	// ImageRef is the image reference the VM was created from (e.g.
	// "flaskapp:latest"), preserved for display. Empty when the VM was started
	// from a raw ImagePath with no registered image.
	ImageRef string
	// ImageName is the name the user ran the image by ("jerboa/redis:7.2"),
	// for display only: ImageRef and ImageDigest say which image it is.
	ImageName string `json:"image_name,omitempty"`
	// Memory is the QEMU memory string (e.g. "256M").
	Memory string
	// CPUs is the number of virtual CPUs; 0 uses QEMU default.
	CPUs int
	// NetworkName is the logical network the VM joins; empty disables
	// networking. Networking is TAP only (SLIRP is not supported), so PortMaps
	// require a non-empty NetworkName. Several VMs can share one network (and
	// its bridge), so this is NOT used as the host TAP device name — see
	// TapName.
	NetworkAliases []string
	NetworkName    string
	// TapName is the host TAP interface name for this VM's network attachment.
	// A TAP device can be enslaved to only one VM at a time, so every VM on a
	// shared bridge needs its own uniquely named TAP. It is assigned per VM at
	// start (derived from the VM ID); when empty, callers fall back to
	// NetworkName for backward compatibility with configs/tests that predate
	// the split. See Config.tapDevice.
	TapName string
	// PortMaps is the list of host-to-guest port forwarding rules, published by
	// a userspace forwarder. Requires TAP networking (a non-empty NetworkName).
	PortMaps []PortMap
	// Env is a list of "KEY=VALUE" environment variable pairs injected at
	// boot time via QEMU fw_cfg. The kernel reads opt/uni/env to consume them.
	Env []string
	// Name is a human-readable identifier for the VM. If empty, the UUID is used.
	Name string
	// Volumes is the list of additional disk images to attach to the VM.
	Volumes []VolumeMount
	// SharedFolders are host directories shared live with the VM.
	SharedFolders []SharedFolder `json:",omitempty"`
	// Attach when true, creates a pipe for streaming serial console output.
	Attach bool
	// AutoRemove is run --rm: the daemon removes the VM once it stops. It is
	// kept with the VM so that a daemon that restarts, and takes over the VM
	// or finds it stopped, still removes it.
	AutoRemove bool `json:"auto_remove,omitempty"`
	// IPAddress is the static IP address to assign to the VM. Requires TAP
	// networking (NetworkName). If empty, no static IP is configured.
	IPAddress string
	// GatewayIP is the guest's default gateway on its network, taken from the
	// network's record.
	GatewayIP string
	// SubnetMask is the CIDR mask for the VM's network (e.g. "24").
	// Used to build the guest network configuration passed via fw_cfg.
	SubnetMask string
	// HealthCheck configures liveness probing for the VM. Nil disables probing.
	HealthCheck *HealthCheckConfig
	// Restart controls automatic restart behavior when the VM exits.
	Restart RestartConfig
	// CPUShares is the cgroup v2 CPU weight (1–10000). 0 means no limit.
	CPUShares uint64
	// MemoryMax is the cgroup v2 memory hard limit in bytes. 0 means no limit.
	MemoryMax int64
	// DiskIOPS is the maximum I/O operations per second for the boot disk. 0 means no limit.
	DiskIOPS uint64
	// DiskBPS is the maximum bytes per second for the boot disk. 0 means no limit.
	DiskBPS int64
	// DiskIOEngine selects the host block I/O engine for every drive:
	// DiskIOEngineSync or DiskIOEngineAsync (io_uring). Empty selects the host
	// default: async for Firecracker on Linux hosts where io_uring works.
	DiskIOEngine string `json:"disk_io_engine,omitempty"`
	// VolumeCache selects how volume drives treat guest flushes:
	// VolumeCacheWriteback (default when empty) or VolumeCacheUnsafe.
	VolumeCache string `json:"volume_cache,omitempty"`
	// Compose is the compose project and service the daemon started the VM
	// for; nil for every other VM. It is kept with the VM and copied to the
	// VM that `jerboa start` replaces it with, so the project finds its VMs
	// whatever their IDs.
	Compose *ComposeOwner `json:"compose,omitempty"`
}

// ComposeOwner names the compose project and service a VM belongs to.
type ComposeOwner struct {
	Project string `json:"project"`
	Service string `json:"service"`
}

// process abstracts an OS process for testability.
type process interface {
	kill() error
	signal(sig os.Signal) error
}

// defaultVMLogMaxBytes bounds the in-memory log capture per VM. A noisy guest
// that writes endlessly to stdout/stderr must not be able to exhaust daemon
// memory and trigger the OOM killer, so only the most recent bytes are kept.
const defaultVMLogMaxBytes int64 = 4 << 20 // 4 MiB

// vmLogMaxBytes is the active per-VM log capture limit. Override at daemon
// startup with SetVMLogMaxBytes before any VM is created.
var vmLogMaxBytes atomic.Int64

func init() { vmLogMaxBytes.Store(defaultVMLogMaxBytes) }

// SetVMLogMaxBytes sets the per-VM in-memory log capture limit in bytes.
// A non-positive value restores the 4 MiB default. Call once at daemon startup.
func SetVMLogMaxBytes(n int64) {
	if n <= 0 {
		n = defaultVMLogMaxBytes
	}
	vmLogMaxBytes.Store(n)
}

// safeBuffer is a concurrency-safe, write-only ring buffer used for VM log
// capture. It retains only the most recent max bytes written; older bytes are
// discarded so memory usage stays bounded regardless of guest output volume.
// What it discards ends at a line break when there is one close enough
// (logLineCutMax), so the log begins with a whole line rather than with the
// end of one: the retained tail can then be a little shorter than max.
type safeBuffer struct {
	mu  sync.Mutex
	buf []byte // retained tail, never longer than max
	max int    // capacity in bytes; resolved lazily on first write
	// dropped counts the bytes discarded so far: where buf starts in all
	// that was written.
	dropped int64
	// run names the numbering dropped belongs to: the run of the VM's
	// console it was given with (startRun), which a daemon that takes the
	// VM over goes on with. Empty when none was.
	run string
}

// logLineCutMax bounds how far past what it must discard safeBuffer looks
// for the end of the line it cut: a longer line stays cut, and a guest that
// prints no line breaks costs at most this much more per write.
const logLineCutMax = 32 << 10

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		b.max = int(vmLogMaxBytes.Load())
		if b.max <= 0 {
			b.max = int(defaultVMLogMaxBytes)
		}
	}
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	// Cap the backing array at exactly max so it can never grow past the limit,
	// even transiently inside append.
	if cap(b.buf) < b.max {
		grown := make([]byte, len(b.buf), b.max)
		copy(grown, b.buf)
		b.buf = grown
	}
	if total := len(b.buf) + n; total > b.max {
		// Drop the oldest bytes of buf followed by p first, so that what is
		// kept never exceeds the capped array.
		drop := lineCut(b.buf, p, total-b.max)
		b.dropped += int64(drop)
		if drop >= len(b.buf) {
			b.buf = append(b.buf[:0], p[drop-len(b.buf):]...)
			return n, nil
		}
		b.buf = b.buf[:copy(b.buf, b.buf[drop:])]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

// lineCut returns how many of the oldest bytes of a followed by b to drop,
// at least drop: drop itself when a line break precedes that point, else up
// to the end of the line it falls in, when that line ends within
// logLineCutMax bytes and something follows it.
func lineCut(a, b []byte, drop int) int {
	at := func(i int) byte {
		if i < len(a) {
			return a[i]
		}
		return b[i-len(a)]
	}
	total := len(a) + len(b)
	if drop == 0 || drop >= total || at(drop-1) == '\n' {
		return drop
	}
	// The line break may end no later than the next-to-last byte: one that
	// ends the data would leave nothing.
	end := min(drop+logLineCutMax, total-1)
	if drop < len(a) {
		if i := bytes.IndexByte(a[drop:min(end, len(a))], '\n'); i >= 0 {
			return drop + i + 1
		}
	}
	if start := max(drop, len(a)); start < end {
		if i := bytes.IndexByte(b[start-len(a):end-len(a)], '\n'); i >= 0 {
			return start + i + 1
		}
	}
	return drop
}

func (b *safeBuffer) Bytes() []byte {
	_, cp := b.Tail()
	return cp
}

// Tail returns a copy of what is retained and where it starts in all that
// was written.
func (b *safeBuffer) Tail() (int64, []byte) {
	_, start, cp := b.RunTail()
	return start, cp
}

// RunTail is Tail with the run its start counts in.
func (b *safeBuffer) RunTail() (string, int64, []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]byte, len(b.buf))
	copy(cp, b.buf)
	return b.run, b.dropped, cp
}

// End returns where the end of what is retained is in all that was written.
func (b *safeBuffer) End() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped + int64(len(b.buf))
}

// startRun names run the count of what is written, and makes it go on from
// start when nothing was written yet: what the buffer holds already was
// counted from where it was.
func (b *safeBuffer) startRun(run string, start int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.run = run
	if len(b.buf) == 0 && b.dropped == 0 {
		b.dropped = start
	}
}

// RuntimeStats holds runtime resource usage for a VM.
type RuntimeStats struct {
	ID         string
	State      string
	CPUPct     float64
	MemBytes   int64
	DiskBytes  int64
	NetRxBytes int64
	NetTxBytes int64
	Timestamp  time.Time
	Source     string
}

// Stats returns the current runtime stats for the VM.
// If no stats provider is available, it returns a minimal snapshot.
func (v *VM) Stats() RuntimeStats {
	v.mu.RLock()
	provider, state := v.statsProvider, v.State
	v.mu.RUnlock()
	if provider != nil {
		return provider()
	}
	return RuntimeStats{
		ID:        v.ID,
		State:     string(state),
		Timestamp: time.Now(),
		Source:    "fallback",
	}
}

// SetStatsProvider sets the function that returns live VM stats.
func (v *VM) SetStatsProvider(fn func() RuntimeStats) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.statsProvider = fn
}

// VM is a managed unikernel instance. All exported fields are read-only after
// Start; internal mutation is guarded by mu.
type VM struct {
	// ID uniquely identifies the VM.
	ID string
	// Cfg is the configuration the VM was created with.
	Cfg Config
	// State is the current lifecycle state.
	State State
	// CreatedAt is when the VM was registered.
	CreatedAt time.Time
	// StartedAt is when the QEMU process started (nil until then).
	StartedAt *time.Time
	// StoppedAt is when the QEMU process exited (nil until then).
	StoppedAt *time.Time
	// DaemonRecovered is true when this VM was recovered from a previous
	// daemon run. The original QEMU process is gone; the VM is in StateStopped.
	DaemonRecovered bool
	// HealthStatus is the latest probe result. "unknown" if no health check.
	HealthStatus HealthStatus
	// RestartCount is the number of times this VM has been restarted.
	RestartCount int

	mu            sync.RWMutex
	warnings      []string // non-fatal runtime warnings surfaced by inspect (e.g. a volume that failed to mount)
	proc          process
	pid           int // OS pid of the hypervisor process; persisted for crash recovery
	done          chan struct{}
	logBuf        safeBuffer
	logPipeReader io.Reader
	logPipeWriter *attachPipe
	console       *consoleTail // the console file the daemon follows, nil when none
	explicitStop  bool
	// stopRequested is set by a stop or kill someone asked for, which
	// explicitStop also covers internal teardowns (a failed start, a
	// snapshot that could not resume): only the former writes the stop
	// notice to the console.
	stopRequested bool
	attachSession *AttachSession
	statsProvider func() RuntimeStats
	hostCleanup   func()
	healthDial    func(context.Context, string, string) (net.Conn, error)
	healthAddress string
	networkStats  func() (int64, int64)
	cgroupMgr     *CgroupManager
}

// Done returns a channel that is closed when the VM reaches StateStopped. A
// VM whose process exited is recorded stopped before it is closed.
// A restart or snapshot restore renews it under mu: read it there.
func (v *VM) Done() <-chan struct{} {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.done
}

// AttachSession captures one VM incarnation's reader and completion signal.
// A snapshot restore may renew VM.done and the console pipe;
// existing attached clients still observe the incarnation they started with.
type AttachSession struct {
	Reader     io.Reader
	Done       <-chan struct{}
	finished   chan struct{}
	finishOnce sync.Once
}

func (s *AttachSession) Finished() <-chan struct{} { return s.finished }
func (s *AttachSession) Finish()                   { s.finishOnce.Do(func() { close(s.finished) }) }

func (v *VM) AttachSession() *AttachSession {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.attachSession == nil {
		v.attachSession = &AttachSession{
			Reader: v.logPipeReader, Done: v.done,
			finished: make(chan struct{}),
		}
	}
	return v.attachSession
}

// GetState returns the current state under a read lock.
func (v *VM) GetState() State {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.State
}

// Logs returns a snapshot of captured QEMU serial console output.
func (v *VM) Logs() []byte {
	return v.logBuf.Bytes()
}

// LogsTail is Logs with where they start in all the console output
// captured for v (what its log buffer has dropped from their front), and the
// run that count belongs to: one that goes on across daemon restarts while
// the VM's VMM runs, empty when the log has none.
func (v *VM) LogsTail() (string, int64, []byte) {
	return v.logBuf.RunTail()
}

// AttachReader returns a reader that streams QEMU serial console output.
// Returns nil if no attach pipe was created (VM not started in attach mode).
func (v *VM) AttachReader() io.Reader {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.logPipeReader
}

// GetTimes returns the start and stop timestamps under a read lock.
func (v *VM) GetTimes() (startedAt, stoppedAt *time.Time) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.StartedAt, v.StoppedAt
}

// GetHealthStatus returns the current health status under a read lock.
func (v *VM) GetHealthStatus() HealthStatus {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.HealthStatus
}

// SetHealthStatus sets the health status under a write lock.
func (v *VM) SetHealthStatus(s HealthStatus) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.HealthStatus = s
}

// GetRestartCount returns the number of times this VM has been restarted.
func (v *VM) GetRestartCount() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.RestartCount
}

// AddWarning records a non-fatal runtime warning about the VM, de-duplicating
// repeats so a repeatedly-observed condition is reported once.
func (v *VM) AddWarning(w string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, existing := range v.warnings {
		if existing == w {
			return
		}
	}
	v.warnings = append(v.warnings, w)
}

// Warnings returns a snapshot of the VM's non-fatal runtime warnings.
func (v *VM) Warnings() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if len(v.warnings) == 0 {
		return nil
	}
	out := make([]string, len(v.warnings))
	copy(out, v.warnings)
	return out
}

// SetExplicitStop marks the VM as explicitly stopped by the user.
// When true, the monitor goroutine will not attempt to restart the VM.
func (v *VM) SetExplicitStop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.explicitStop = true
}

// IsExplicitStop returns whether the VM was explicitly stopped.
func (v *VM) IsExplicitStop() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.explicitStop
}

// transition atomically moves v to state to, validating the edge and logging.
func (v *VM) transition(to State) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !slices.Contains(validTransitions[v.State], to) {
		return fmt.Errorf("%w %s → %s", ErrInvalidTransition, v.State, to)
	}
	from := v.State
	v.State = to
	slog.Info("vm state transition", "vm_id", v.ID, "from", from, "to", to)
	if to == StateStopped {
		close(v.done)
	}
	return nil
}

// stopAndRecord moves v to stopped as transition does, then runs record,
// which persists the stopped VM, and only then closes done. Whoever waits on
// Done (a stop, the daemon stopping its VMs before it exits, the removal of a
// --rm VM) so finds the stopped state already on disk: a daemon that exits
// once its VMs are done cannot cut the last record short and leave the VM
// recorded as stopping. On an invalid edge nothing changes and record is not
// run.
func (v *VM) stopAndRecord(record func()) error {
	v.mu.Lock()
	if !slices.Contains(validTransitions[v.State], StateStopped) {
		from := v.State
		v.mu.Unlock()
		return fmt.Errorf("%w %s → %s", ErrInvalidTransition, from, StateStopped)
	}
	from := v.State
	v.State = StateStopped
	// The done of this run: a restore that renews v.done once the VM is
	// stopped leaves this one to be closed here.
	done := v.done
	v.mu.Unlock()
	slog.Info("vm state transition", "vm_id", v.ID, "from", from, "to", StateStopped)
	defer close(done)
	record()
	return nil
}

// DisplayImage is how listings show the image a VM runs: the name it was run
// by, else its reference, else the disk path the user gave.
func (c Config) DisplayImage() string {
	switch {
	case c.ImageName != "":
		return c.ImageName
	case c.ImageRef != "":
		return c.ImageRef
	}
	return c.ImagePath
}
