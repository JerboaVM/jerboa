//go:build e2e

package e2e

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// cfgTemplates is the [templates] of the "cfg" image: a default each for
// GREETING and COLOR, and API_KEY required and secret.
const cfgTemplates = `[templates]
files = ["/etc/fsprobe/app.conf"]

[templates.vars.GREETING]
default = "hello"

[templates.vars.COLOR]
default = "blue"

[templates.vars.API_KEY]
required = true
secret = true
`

// newSecret returns a value no file of a fresh HOME holds by chance.
func newSecret(t *testing.T) string {
	t.Helper()
	var b [12]byte
	_, err := rand.Read(b[:])
	require.NoError(t, err)
	return "e2e-secret-" + hex.EncodeToString(b[:])
}

// TestTemplates runs an image whose configuration file is a template: the
// run's -e and --env-file render it, a required variable refuses a run
// without it before anything starts, and a secret variable reaches the
// program only through the file.
func TestTemplates(t *testing.T) {
	e := newEnv(t)
	e.buildFSProbe("cfg", cfgTemplates)
	netName, _ := e.network()
	secret := newSecret(t)

	t.Run("missing required variable is refused before the VM starts", func(t *testing.T) {
		out := e.fails("run", "cfg", "--network", netName, "--name", "norequired", "-e", "GREETING=hi")
		require.Contains(t, out, "API_KEY", "the error names the variable that is missing")
		require.Empty(t, e.ps(), "a refused run leaves no VM")
		require.Empty(t, e.configVolumeDirs(), "a refused run leaves no configuration volume")
	})

	var dflt, set, file *guest
	t.Run("defaults", func(t *testing.T) {
		dflt = e.startGuest(guestOpts{name: "dflt", image: "cfg", network: netName, env: []string{"API_KEY=" + secret}})
		cfg := dflt.config(t)
		require.Equal(t, "hello", cfg["greeting"])
		require.Equal(t, "blue", cfg["color"])
		require.Equal(t, secret, cfg["api_key"], "the secret reaches the program through its file")
		require.Equal(t, "${GREETING}", cfg["literal"], "$${NAME} writes ${NAME}")
		require.Equal(t, "${UNDECLARED}", cfg["undeclared"], "an undeclared ${NAME} is left alone")
	})

	t.Run("-e overrides a default", func(t *testing.T) {
		set = e.startGuest(guestOpts{name: "set", image: "cfg", network: netName, env: []string{"GREETING=hola", "API_KEY=" + secret}})
		cfg := set.config(t)
		require.Equal(t, "hola", cfg["greeting"])
		require.Equal(t, "blue", cfg["color"], "a variable the run does not set keeps its default")
		require.Contains(t, set.guestEnv(), "GREETING=hola", "a variable that is not secret stays in the environment")
	})

	t.Run("--env-file", func(t *testing.T) {
		envFile := filepath.Join(e.root, "cfg.env")
		require.NoError(t, os.WriteFile(envFile, []byte("GREETING=from-file\nCOLOR=green\nAPI_KEY="+secret+"\n"), 0o600))
		file = e.startGuest(guestOpts{name: "file", image: "cfg", network: netName, args: []string{"--env-file", envFile}})
		cfg := file.config(t)
		require.Equal(t, "from-file", cfg["greeting"])
		require.Equal(t, "green", cfg["color"])
		require.Equal(t, secret, cfg["api_key"])
	})

	t.Run("the secret is nowhere but in the rendered file", func(t *testing.T) {
		if dflt == nil || set == nil || file == nil {
			t.Skip("needs the guests of the subtests above")
		}
		require.NoError(t, os.Remove(filepath.Join(e.root, "cfg.env")))
		for _, g := range []*guest{dflt, set, file} {
			for _, kv := range g.guestEnv() {
				require.NotContainsf(t, kv, secret, "the secret is in the environment of guest %s", g.name)
				require.Falsef(t, strings.HasPrefix(kv, "API_KEY="), "API_KEY is in the environment of guest %s", g.name)
			}
			require.NotContains(t, e.ok("inspect", g.id), secret, "inspect shows the secret")
			require.NotContains(t, e.logs(g.id), secret, "the console shows the secret")
			require.Contains(t, e.logs(g.id), "FSPROBE_READY", "the console is the guest's (the check above is not vacuous)")
		}
		require.NotContains(t, e.ok("ps"), secret)
		require.NotContains(t, e.ok("--output", "json", "ps"), secret)
		require.NotContains(t, e.daemonLog(), secret, "the daemon's log holds the secret")

		// On disk the secret is only in the configuration volumes, one
		// per VM, private to the daemon's user.
		vols := e.configVolumeDirs()
		require.Len(t, vols, 3, "one configuration volume per VM")
		for _, hit := range filesHolding(t, e.root, secret) {
			inVolume := false
			for _, v := range vols {
				inVolume = inVolume || strings.HasPrefix(hit, v+string(filepath.Separator))
			}
			require.Truef(t, inVolume, "the secret is in %s, which is not a configuration volume", hit)
			if runtime.GOOS != "windows" {
				fi, err := os.Stat(hit)
				require.NoError(t, err)
				require.Equalf(t, os.FileMode(0o600), fi.Mode().Perm(), "%s holds the secret with mode %v", hit, fi.Mode().Perm())
			}
		}

		// Removed with its VM, the volume takes the secret with it.
		for _, g := range []*guest{dflt, set, file} {
			e.stopAndRemove(g.id)
		}
		require.Empty(t, e.configVolumeDirs(), "the configuration volumes outlive their VMs")
		require.Empty(t, filesHolding(t, e.root, secret), "the secret is left on disk after its VMs were removed")
	})

	t.Run("restart policy, daemon restart and recovery keep the configuration", func(t *testing.T) {
		want := map[string]string{"greeting": "kept", "color": "blue", "api_key": secret}
		check := func(g *guest, when string) {
			t.Helper()
			cfg := g.config(t)
			for k, v := range want {
				require.Equalf(t, v, cfg[k], "%s %s", k, when)
			}
		}
		g := e.startGuest(guestOpts{name: "keep", image: "cfg", network: netName,
			env: []string{"GREETING=kept", "API_KEY=" + secret}, args: []string{"--restart", "on-failure"}})
		check(g, "at the first boot")
		vols := e.configVolumeDirs()
		require.Len(t, vols, 1)

		// The restart policy boots the program again on the same volume,
		// in a VM that replaces this one under the same name.
		g.exitAndWaitRestart()
		check(g, "after the restart policy started the VM again")

		// A daemon killed under the VM adopts it on start.
		boot := g.boot()
		e.killDaemon()
		e.startDaemon()
		switch state := e.vmState(g.name); {
		case state == "running":
			require.Equal(t, boot, g.boot(), "the VM was adopted, not started again")
			check(g, "after the daemon was killed and started again")
		case runtime.GOOS == "windows" && state == "stopped":
			// As TestDaemonKilledWhileVMsRun allows: what matters here is
			// that the configuration volume goes with the VM below.
			t.Logf("the daemon did not adopt the VM on Windows (%q)", state)
		default:
			t.Fatalf("after the daemon was killed and started again the VM is %q, not adopted", state)
		}
		// (A restart policy does not apply to an adopted VM: the daemon did
		// not start its VMM and cannot read how it exited. See adoptMonitor.)

		// A clean restart of the daemon.
		e.restartDaemon()
		t.Logf("after a clean daemon restart the VM is %q", e.vmState(g.name))
		if e.vmState(g.name) == "running" {
			check(g, "after a clean daemon restart")
		}
		require.Equal(t, vols, e.configVolumeDirs(), "the VM keeps its one configuration volume")
		if e.vmState(g.name) == "running" {
			e.ok("stop", g.name)
			e.waitState(g.name, "stopped", 60*time.Second)
		}
		e.ok("rm", g.name)
		require.Empty(t, e.configVolumeDirs())
		require.Empty(t, filesHolding(t, e.root, secret))
	})
}

// TestTemplatesNeedDaemonCapability builds an image with [templates]
// against a daemon that does not apply them (one that announces no
// "templates", as Jerboa 0.1.1 does): the build is refused, with what to do.
func TestTemplatesNeedDaemonCapability(t *testing.T) {
	e := newEnv(t)
	sock := filepath.Join(e.root, "old.sock")
	served := fakeOldDaemon(t, sock)
	dir := filepath.Join(e.root, "img-old")
	bin := compileFSProbe(t)
	rootfs := filepath.Join(dir, "rootfs")
	require.NoError(t, os.MkdirAll(filepath.Join(rootfs, "etc", "fsprobe"), 0o755))
	binData, err := os.ReadFile(bin)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(rootfs, "fsprobe"), binData, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "fsprobe", "app.conf"), []byte(fsprobeTemplate), 0o644))
	toml := "[build]\nlang = \"raw\"\n\n[[copy]]\nsrc = \"rootfs\"\ndst = \"/\"\n\n[program]\npath = \"/fsprobe\"\n\n" + cfgTemplates
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unikernel.toml"), []byte(toml), 0o600))

	res := e.runWith([]string{"JERBOA_HOST=unix://" + sock}, buildArgs(dir, "cfg")...)
	require.Equalf(t, 1, res.code, "a build with [templates] on a daemon without them must fail:\n%s", res.all())
	out := res.all()
	require.Contains(t, out, "does not apply [templates]")
	require.Contains(t, out, "0.1.1", "the error names the daemon's version")
	require.Contains(t, out, "jerboa daemon restart", "the error says what to do")
	require.NotContains(t, served(), "Image.Build", "nothing was built on the old daemon")
	require.Contains(t, served(), "Daemon.Version", "the client asked the daemon what it applies")
}

// runWith runs the CLI with extra environment, which wins over the env's
// (os/exec keeps the last value of a name).
func (e *env) runWith(extra []string, args ...string) result {
	return e.runEnvFor(3*time.Minute, extra, args...)
}

// fakeOldDaemon serves the daemon's protocol on sock the way Jerboa 0.1.1
// answers Daemon.Version (a version and nothing it applies), refuses every
// other method, and returns the methods it was asked for.
func fakeOldDaemon(t *testing.T, sock string) func() []string {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var methods []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				dec := json.NewDecoder(bufio.NewReader(c))
				enc := json.NewEncoder(c)
				for {
					var req struct {
						ID     any    `json:"id"`
						Method string `json:"method"`
					}
					if err := dec.Decode(&req); err != nil {
						return
					}
					mu.Lock()
					methods = append(methods, req.Method)
					mu.Unlock()
					resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
					if req.Method == "Daemon.Version" {
						resp["result"] = map[string]string{"version": "0.1.1"}
					} else {
						resp["error"] = map[string]any{"code": -32601, "message": fmt.Sprintf("method %s not found", req.Method)}
					}
					if err := enc.Encode(resp); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}
