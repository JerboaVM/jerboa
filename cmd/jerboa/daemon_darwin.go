package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/daemonfile"
	hypervisorpkg "github.com/AitorConS/jerboa/internal/hypervisor"
)

// nativeService is the launchd label of the daemon of the account's own home,
// which Jerboa Desktop manages too.
const nativeService = "dev.jerboa.daemon"

// accountHome is the home directory of the account in the user database,
// which launchd gives its jobs whatever HOME the caller has; tests replace it.
var accountHome = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("look up the current user: %w", err)
	}
	return u.HomeDir, nil
}

// sameDir reports whether a and b name the same directory, following
// symbolic links (/var and /private/var on macOS).
func sameDir(a, b string) bool {
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// nativeLabel is the launchd label of the daemon whose data lives under home.
// The account's own home keeps nativeService; any other HOME (a sandbox, CI,
// a test) gets a label of its own, so starting or stopping it never touches
// the user's daemon.
func nativeLabel(home string) (string, error) {
	acct, err := accountHome()
	if err != nil {
		return "", fmt.Errorf("find the account's home directory: %w", err)
	}
	if acct != "" && sameDir(home, acct) {
		return nativeService, nil
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		return "", fmt.Errorf("home directory %s: %w", home, err)
	}
	// /tmp/x and /private/tmp/x are one home, and one daemon: stop and
	// status must find the daemon start made, whichever spelling they get.
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return nativeService + ".home-" + hex.EncodeToString(sum[:6]), nil
}

// nativeTempDir is the TMPDIR of the daemon of label: none for the account's
// own daemon, which keeps the one launchd gives it, and a private directory
// of its own for any other, so a daemon started with another HOME (a test, a
// sandbox) neither shares the user's VM runtime directory nor sweeps what
// Spark leaves in the user's TMPDIR. It is short, under /private/tmp rather
// than in that HOME: the sockets of every VM are made in it, and macOS limits
// a socket path to 103 bytes.
func nativeTempDir(label string) string {
	suffix, ok := strings.CutPrefix(label, nativeService+".")
	if !ok || suffix == "" {
		return ""
	}
	return filepath.Join("/private/tmp", fmt.Sprintf("jerboa-%d-%s", os.Getuid(), suffix))
}

// ensurePrivateTempDir makes dir, or takes it if it is already this user's
// directory and closed to others: anything else (another owner, a symbolic
// link, open permissions) could have been planted by another local user.
func ensurePrivateTempDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("make the daemon's temporary directory: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("daemon temporary directory: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("daemon temporary directory %s is not a private directory of this user; remove it and try again", dir)
	}
	return nil
}

// launchdJob is what the plist of the managed daemon says.
type launchdJob struct {
	label    string
	bin      string
	endpoint string
	home     string
	// args follow --host: Spark and observability flags, as plist strings.
	args     string
	token    string
	obsToken string
	log      string
	// tmpDir, when set, is the job's TMPDIR.
	tmpDir string
}

// plist renders the launchd job. HOME is set explicitly: launchd starts jobs
// with the account's home, and jerboad keeps its store, signing policy and
// socket under $HOME/.jerboa, so without it a daemon started with another
// HOME would use the user's real data.
func (j launchdJob) plist() string {
	obsEnv := ""
	if j.obsToken != "" {
		obsEnv = "<key>JERBOA_OBSERVABILITY_TOKEN</key><string>" + xmlText(j.obsToken) + "</string>"
	}
	if j.tmpDir != "" {
		obsEnv += "<key>TMPDIR</key><string>" + xmlText(j.tmpDir+"/") + "</string>"
	}
	return `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>
 <key>Label</key><string>` + xmlText(j.label) + `</string>
 <key>ProgramArguments</key><array><string>` + xmlText(j.bin) + `</string><string>--host</string><string>` + xmlText(j.endpoint) + `</string>` + j.args + `</array>
 <key>EnvironmentVariables</key><dict><key>HOME</key><string>` + xmlText(j.home) + `</string><key>JERBOA_AUTH_TOKEN</key><string>` + xmlText(j.token) + `</string>` + obsEnv + `<key>PATH</key><string>/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
 <key>RunAtLoad</key><true/><key>ExitTimeOut</key><integer>` + strconv.Itoa(jobExitTimeout) + `</integer><key>StandardOutPath</key><string>` + xmlText(j.log) + `</string><key>StandardErrorPath</key><string>` + xmlText(j.log) + `</string></dict></plist>`
}

// launchctl runs /bin/launchctl with args and returns its combined output;
// tests replace it with a simulated launchd.
var launchctl = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
}

// jobExitTimeout is the ExitTimeOut of the launchd job: how long launchd
// waits after its SIGTERM before it kills the daemon. A daemon that stops
// first stops its running VMs, each asked to power down and killed after
// its grace (40 seconds), all at once; launchd's default of 20 seconds would
// kill the daemon while it does, and leave the VMs running.
const jobExitTimeout = 90

// serviceGoneTimeout bounds the wait for launchd to forget a service after
// bootout: launchd sends SIGTERM and, after the job's exit timeout, SIGKILL,
// so a job that is still registered well past that is stuck.
// serviceGonePoll is how often launchd is asked meanwhile. Tests shorten both.
var (
	serviceGoneTimeout = (jobExitTimeout + 10) * time.Second
	serviceGonePoll    = 25 * time.Millisecond
)

// serviceRegistered reports whether launchd knows service.
func serviceRegistered(ctx context.Context, service string) bool {
	_, err := launchctl(ctx, "print", service)
	return err == nil
}

// bootoutGone reports whether a failed bootout failed only because the
// service is already on its way out: launchd answers ESRCH ("Boot-out
// failed: 3: No such process") for a job it has already sent SIGTERM.
func bootoutGone(out []byte, err error) bool {
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 3 {
		return true
	}
	return bytes.Contains(out, []byte("No such process"))
}

// bootoutService removes service from launchd, if it is there, and waits until
// launchd no longer knows it. bootout returns as soon as launchd has sent the
// job SIGTERM, while the job is still registered and exiting; a bootstrap or a
// second bootout in that window fails, which made "daemon restart" fail about
// half the time and leave the daemon stopped.
func bootoutService(ctx context.Context, service string) error {
	if !serviceRegistered(ctx, service) {
		return nil
	}
	if out, err := launchctl(ctx, "bootout", service); err != nil && !bootoutGone(out, err) {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	deadline := time.Now().Add(serviceGoneTimeout)
	for serviceRegistered(ctx, service) {
		if time.Now().After(deadline) {
			return fmt.Errorf("launchd still has %s %s after bootout; check it with launchctl print %s", service, serviceGoneTimeout, service)
		}
		select {
		case <-ctx.Done():
		case <-time.After(serviceGonePoll):
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wait for launchd to remove %s: %w", service, err)
		}
	}
	if err := ctx.Err(); err != nil {
		// print failed because the context ended, not because the job went.
		return fmt.Errorf("wait for launchd to remove %s: %w", service, err)
	}
	return nil
}

func nativeDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func nativeDaemonCommand(cmd *cobra.Command, action string, opts daemonOpts) error {
	override := ""
	if flag := cmd.Flag("host"); flag != nil && flag.Changed {
		override = flag.Value.String()
	}
	if override == "" {
		if flag := cmd.Flag("socket"); flag != nil && flag.Changed {
			override = flag.Value.String()
		}
	}
	endpoint := config.ResolveEndpoint(override)
	// Managed launchd instances always use this user's private local socket.
	if endpoint != config.DefaultEndpoint() {
		return fmt.Errorf("native daemon lifecycle requires the default local socket; unset JERBOA_HOST and daemon.endpoint")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("find the home directory: %w", err)
	}
	label, err := nativeLabel(home)
	if err != nil {
		return err
	}
	service := nativeDomain() + "/" + label
	if action == "stop" || action == "restart" {
		if c := dialNativeDaemon(endpoint); c != nil {
			prepareDaemonExit(cmd.Context(), c, action == "restart", cmd.ErrOrStderr())
			_ = c.Close()
		}
		// Only stop the named launchd service; never signal a PID from a stale file.
		if err := bootoutService(cmd.Context(), service); err != nil {
			return fmt.Errorf("stop native daemon: %w", err)
		}
		if action == "stop" {
			// What the stopped daemon and its VMs left in their own
			// temporary directory goes with them; it is only removed when
			// it is the private directory start made.
			if tmp := nativeTempDir(label); tmp != "" {
				if _, err := os.Lstat(tmp); err == nil && ensurePrivateTempDir(tmp) == nil {
					if err := os.RemoveAll(tmp); err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: remove %s: %v\n", tmp, err)
					}
				}
			}
			return nil
		}
	}
	dir := filepath.Join(home, ".jerboa")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}

	observabilityArgs := ""
	dirty := false
	for _, f := range []struct {
		name, value string
		dst         *string
	}{
		{"--metrics-addr", opts.metricsAddr, &cfg.Daemon.MetricsAddr},
		{"--ui-addr", opts.uiAddr, &cfg.Daemon.UIAddr},
		{"--trace-addr", opts.traceAddr, &cfg.Daemon.TraceAddr},
		{"--log-format", opts.logFormat, &cfg.Daemon.LogFormat},
	} {
		if f.value != "" && f.value != *f.dst {
			*f.dst = f.value
			dirty = true
		}
		if *f.dst != "" {
			observabilityArgs += "<string>" + f.name + "</string><string>" + xmlText(*f.dst) + "</string>"
		}
	}
	if ensureObservabilityToken(cfg) {
		dirty = true
	}
	if dirty {
		if err := config.Save(config.DefaultPath(), cfg); err != nil {
			return err
		}
	}
	token := config.ResolveToken()
	if token == "" {
		token, err = daemonfile.LoadOrCreateToken(daemonJSONPath())
		if err != nil {
			return err
		}
	}
	if daemonfile.Healthy(cmd.Context(), endpoint, token) {
		return nil
	}
	bin := cfg.Daemon.JerboadPath
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		bin = filepath.Join(filepath.Dir(self), "jerboad")
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return err
	}
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("native jerboad missing: %w", err)
	}
	sparkArgs, err := nativeSparkArgs(filepath.Dir(bin))
	if err != nil {
		return err
	}
	log := filepath.Join(dir, "jerboad.log")
	tmpDir := nativeTempDir(label)
	if tmpDir != "" {
		if err := ensurePrivateTempDir(tmpDir); err != nil {
			return err
		}
	}
	plist := launchdJob{
		label: label, bin: bin, endpoint: endpoint, home: home,
		args: sparkArgs + observabilityArgs, token: token, obsToken: cfg.Daemon.ObservabilityToken, log: log,
		tmpDir: tmpDir,
	}.plist()
	plistPath := filepath.Join(dir, label+".plist")
	if err := os.WriteFile(plistPath, []byte(plist), 0600); err != nil {
		return err
	}
	if err := os.Chmod(plistPath, 0600); err != nil {
		return err
	}
	// Replace a registered but dead service left by a failed start.
	if err := bootoutService(cmd.Context(), service); err != nil {
		return fmt.Errorf("replace native service: %w", err)
	}
	if out, err := launchctl(cmd.Context(), "bootstrap", nativeDomain(), plistPath); err != nil {
		return fmt.Errorf("start native daemon: %w: %s", err, strings.TrimSpace(string(out)))
	}
	deadline := time.Now().Add(20 * time.Second)
	for !daemonfile.Healthy(cmd.Context(), endpoint, token) {
		if time.Now().After(deadline) {
			return fmt.Errorf("native daemon did not start; see %s", log)
		}
		select {
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if err := daemonfile.Save(daemonJSONPath(), token, endpoint); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "native ARM64 daemon running at %s\n", endpoint)
	return nil
}

// exitingDaemon is what prepareDaemonExit asks of the daemon; tests fake it.
type exitingDaemon interface {
	DaemonInfo(ctx context.Context) (api.DaemonInfo, error)
	List(ctx context.Context) ([]api.VMInfo, error)
	ShutdownKeepingVMs(ctx context.Context) error
}

// dialNativeDaemon connects to the managed daemon at endpoint, or returns
// nil when it does not answer (not running, or a stale token).
func dialNativeDaemon(endpoint string) *api.Client {
	token := config.ResolveToken()
	if token == "" {
		if t, _, err := daemonfile.Load(daemonJSONPath()); err == nil {
			token = t
		}
	}
	c, err := api.DialWithToken(endpoint, token)
	if err != nil {
		return nil
	}
	return c
}

// prepareDaemonExit readies the daemon for the SIGTERM launchd sends it. A
// daemon that stops stops its running VMs first, as jerboa stop does: stop
// says so, since that can take up to their grace period. A restart asks the
// daemon to leave them running for the daemon that replaces it, which takes
// them over (Daemon.Shutdown with keep_vms); a daemon that cannot (one from
// before 0.1.4) ends them, and restart says that instead. Nothing here is
// fatal: launchd stops the daemon either way.
func prepareDaemonExit(ctx context.Context, c exitingDaemon, restart bool, stderr io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	running := 0
	if vms, err := c.List(ctx); err == nil {
		for _, v := range vms {
			if v.State == "running" || v.State == "starting" {
				running++
			}
		}
	}
	if !restart {
		if running > 0 {
			fmt.Fprintf(stderr, "stopping %s before the daemon exits\n", plural(running, "running VM", "running VMs"))
		}
		return
	}
	info, err := c.DaemonInfo(ctx)
	if err != nil || !info.KeepVMs {
		if running > 0 {
			fmt.Fprintf(stderr, "the running daemon (%s) cannot leave its VMs to the next one: %s will end with it\n",
				orUnknown(info.Version), plural(running, "running VM", "running VMs"))
		}
		return
	}
	if err := c.ShutdownKeepingVMs(ctx); err != nil {
		fmt.Fprintf(stderr, "warning: could not ask the daemon to keep its VMs running across the restart: %v\n", err)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func orUnknown(version string) string {
	if version == "" {
		return "version unknown"
	}
	return version
}

// nativeSparkArgs names the Spark executable for the launchd job: the one
// JERBOA_SPARK_BIN names, else the one beside the daemon in a bundle, else
// the one on PATH or in Homebrew.
func nativeSparkArgs(binDir string) (string, error) {
	bin := sparkEnv("BIN")
	if bin == "" {
		bin = filepath.Join(binDir, hypervisorpkg.DefaultBin)
		if _, err := os.Stat(bin); err != nil {
			bin, err = exec.LookPath(hypervisorpkg.DefaultBin)
			if err != nil {
				bin = filepath.Join("/opt/homebrew/bin", hypervisorpkg.DefaultBin)
			}
		}
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(bin); err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return "", fmt.Errorf("native %s executable missing at %s", hypervisorpkg.Label, bin)
	}
	args := "<string>--spark-bin</string><string>" + xmlText(bin) + "</string>"
	if policy := sparkEnv("SECURITY"); policy != "" {
		policy, err = filepath.Abs(policy)
		if err != nil {
			return "", err
		}
		args += "<string>--spark-security</string><string>" + xmlText(policy) + "</string>"
	}
	return args, nil
}

// sparkEnv reads JERBOA_SPARK_<name>.
func sparkEnv(name string) string { return os.Getenv("JERBOA_SPARK_" + name) }
