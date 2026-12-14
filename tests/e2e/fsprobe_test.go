//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The fsprobe guest (testdata/fsprobe) is compiled once per test run, on the
// host, for the guests' architecture, and packaged in each daemon's HOME
// with `jerboa pkg create`: a raw image of that package can then carry the
// files the tests need (a template) besides the program, which a Go image
// of the probe cannot.
var fsprobeBin struct {
	once sync.Once
	path string
	err  error
}

// fsprobeArch is the architecture of the guests this host runs.
func fsprobeArch() string {
	if runtime.GOOS == "darwin" {
		return "arm64"
	}
	return runtime.GOARCH
}

func compileFSProbe(t *testing.T) string {
	t.Helper()
	fsprobeBin.once.Do(func() {
		dir, err := os.MkdirTemp(suite.cache, "fsprobe-src-")
		if err != nil {
			fsprobeBin.err = err
			return
		}
		src, err := os.ReadFile(filepath.Join("testdata", "fsprobe", "main.go"))
		if err != nil {
			fsprobeBin.err = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), src, 0o600); err != nil {
			fsprobeBin.err = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fsprobe\n\ngo 1.25\n"), 0o600); err != nil {
			fsprobeBin.err = err
			return
		}
		out := filepath.Join(suite.cache, "fsprobe-"+fsprobeArch())
		cmd := exec.Command("go", "build", "-trimpath", "-o", out, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+fsprobeArch(), "GOFLAGS=-mod=mod", "GOWORK=off")
		if msg, err := cmd.CombinedOutput(); err != nil {
			fsprobeBin.err = fmt.Errorf("compile fsprobe: %w\n%s", err, msg)
			return
		}
		fsprobeBin.path = out
	})
	if fsprobeBin.err != nil {
		if _, err := exec.LookPath("go"); err != nil {
			missing(t, "the fsprobe guest is compiled with go, which is not on PATH")
		}
		require.NoError(t, fsprobeBin.err)
	}
	return fsprobeBin.path
}

// fsprobeTemplate is the template the fsprobe image renders: declared
// variables, a literal ${...} and one nobody declared.
const fsprobeTemplate = `greeting=${GREETING}
color=${COLOR}
api_key=${API_KEY}
literal=$${GREETING}
undeclared=${UNDECLARED}
`

// fsprobeDirs are the mount points every fsprobe image has.
const fsprobeDirs = `dirs = ["/data", "/mnt/a", "/mnt/b", "/mnt/c"]`

// buildFSProbe builds the fsprobe guest as image name, with extra appended
// to its unikernel.toml ([templates], [init], ...). The package it is made
// from is created in this env's HOME the first time.
func (e *env) buildFSProbe(name, extra string) {
	e.t.Helper()
	bin := compileFSProbe(e.t)
	tpl := filepath.Join(e.root, "fsprobe-files", "app.conf")
	if _, err := os.Stat(tpl); err != nil {
		require.NoError(e.t, os.MkdirAll(filepath.Dir(tpl), 0o755))
		require.NoError(e.t, os.WriteFile(tpl, []byte(fsprobeTemplate), 0o644))
		e.ok("pkg", "create", "fsprobe:1.0.0", bin, "--program-path", "/fsprobe",
			"--map", tpl+"=/etc/fsprobe/app.conf", "--description", "e2e fsprobe")
	}
	dir := filepath.Join(e.root, "img-"+name)
	require.NoError(e.t, os.MkdirAll(dir, 0o755))
	toml := "[build]\nlang = \"raw\"\npkg_source = \"jerboa\"\npkgs = [\"fsprobe:1.0.0\"]\n" + fsprobeDirs +
		"\n\n[program]\npath = \"/fsprobe\"\n\n" + extra
	require.NoError(e.t, os.WriteFile(filepath.Join(dir, "unikernel.toml"), []byte(toml), 0o600))
	e.ok(buildArgs(dir, name)...)
}

// fsResult is what fsprobe answers to a file operation.
type fsResult struct {
	OK    bool     `json:"ok"`
	Data  string   `json:"data"`
	Names []string `json:"names"`
	Error string   `json:"error"`
}

func (g *guest) fsCall(op string, q url.Values) fsResult {
	g.e.t.Helper()
	var r fsResult
	g.getJSON("/"+op+"?"+q.Encode(), &r)
	return r
}

// cat returns the guest's file at path, or the error reading it.
func (g *guest) cat(path string) fsResult {
	g.e.t.Helper()
	return g.fsCall("cat", url.Values{"path": {path}})
}

func (g *guest) put(path, data string) fsResult {
	g.e.t.Helper()
	return g.fsCall("put", url.Values{"path": {path}, "data": {data}})
}

func (g *guest) symlink(target, link string) fsResult {
	g.e.t.Helper()
	return g.fsCall("symlink", url.Values{"target": {target}, "link": {link}})
}

func (g *guest) ls(path string) fsResult {
	g.e.t.Helper()
	return g.fsCall("ls", url.Values{"path": {path}})
}

// config returns the rendered template as the guest reads it, as a map.
// It fails t, the test that asks.
func (g *guest) config(t *testing.T) map[string]string {
	t.Helper()
	var r struct {
		Config string `json:"config"`
		Error  string `json:"error"`
	}
	body := g.getJSONIn(t, "/", &r)
	require.Emptyf(t, r.Error, "guest %s cannot read its configuration file: %s (it answered: %s)", g.name, r.Error, body)
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(r.Config), "\n") {
		k, v, _ := strings.Cut(line, "=")
		out[k] = v
	}
	return out
}

// boot returns what tells this start of the guest's program from another.
func (g *guest) boot() string {
	g.e.t.Helper()
	var r struct {
		Boot string `json:"boot"`
	}
	g.getJSON("/", &r)
	require.NotEmpty(g.e.t, r.Boot)
	return r.Boot
}

// exitAndWaitRestart ends the guest's program with a failure status and
// waits until its restart policy has started it again.
func (g *guest) exitAndWaitRestart() {
	g.e.t.Helper()
	before := g.boot()
	g.get("/exit?code=3")
	require.Eventuallyf(g.e.t, func() bool {
		var r struct {
			Boot string `json:"boot"`
		}
		code, body, err := httpGet(g.url("/"))
		if err != nil || code != 200 || json.Unmarshal([]byte(body), &r) != nil {
			return false
		}
		return r.Boot != "" && r.Boot != before
	}, 90*time.Second, 300*time.Millisecond, "guest %s was not started again by its restart policy (state %q)", g.name, g.e.vmState(g.name))
}

// guestEnv returns the environment the guest's program sees.
func (g *guest) guestEnv() []string {
	g.e.t.Helper()
	var r struct {
		Env []string `json:"env"`
	}
	g.getJSON("/env", &r)
	return r.Env
}

// sparkCaps is what the suite's Spark says it can do (spark --capabilities).
type sparkCaps struct {
	SharedFolders    bool `json:"shared_folders"`
	MaxSharedFolders int  `json:"max_shared_folders"`
}

var sparkCapsOnce struct {
	once sync.Once
	caps sparkCaps
	err  error
}

func suiteSparkCaps(t *testing.T) sparkCaps {
	t.Helper()
	sparkCapsOnce.once.Do(func() {
		var out bytes.Buffer
		cmd := exec.Command(suite.spark, "--capabilities")
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			sparkCapsOnce.err = fmt.Errorf("%s --capabilities: %w", suite.spark, err)
			return
		}
		sparkCapsOnce.err = json.Unmarshal(out.Bytes(), &sparkCapsOnce.caps)
	})
	if sparkCapsOnce.err != nil {
		missing(t, "cannot read the capabilities of Spark: %v", sparkCapsOnce.err)
	}
	return sparkCapsOnce.caps
}

type volumeDetail struct {
	ID        string `json:"id"`
	DiskPath  string `json:"disk_path"`
	Ephemeral bool   `json:"ephemeral"`
}

func (e *env) volumeDetails() []volumeDetail {
	e.t.Helper()
	var rows []volumeDetail
	e.jsonOut(&rows, "volume", "ls")
	return rows
}

// copyVolumes returns the volumes runs made for -v DIR:/path:copy.
func (e *env) copyVolumes() []volumeDetail {
	e.t.Helper()
	var out []volumeDetail
	for _, v := range e.volumeDetails() {
		if v.Ephemeral || strings.HasPrefix(v.ID, "copy-") {
			out = append(out, v)
		}
	}
	return out
}

// copyVolumeDirs returns what is left on disk of the volumes runs copied
// folders into, whether the daemon lists them or not.
func (e *env) copyVolumeDirs() []string {
	e.t.Helper()
	var out []string
	_ = filepath.WalkDir(e.home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // a file that went away while walking
		}
		if strings.HasPrefix(d.Name(), "copy-") {
			out = append(out, path)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	return out
}

// configVolumeDirs returns the configuration volumes the daemon keeps.
func (e *env) configVolumeDirs() []string {
	e.t.Helper()
	var out []string
	_ = filepath.WalkDir(e.home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // a file that went away while walking
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), "jcfg-") {
			out = append(out, path)
			return filepath.SkipDir
		}
		return nil
	})
	return out
}

// filesHolding returns every file under root whose bytes contain needle.
func filesHolding(t *testing.T, root, needle string) []string {
	t.Helper()
	var hits []string
	n := []byte(needle)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // sockets and files that went away
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if containsFile(path, n) {
			hits = append(hits, path)
		}
		return nil
	})
	require.NoError(t, err)
	return hits
}

// containsFile reads path in chunks that overlap by len(needle)-1 bytes, so
// a match across two reads is found, and a disk of a GiB is never in memory
// at once.
func containsFile(path string, needle []byte) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 1<<20+len(needle))
	keep := 0
	for {
		n, err := f.Read(buf[keep:])
		if n > 0 {
			if bytes.Contains(buf[:keep+n], needle) {
				return true
			}
			total := keep + n
			keep = min(len(needle)-1, total)
			copy(buf, buf[total-keep:total])
		}
		if err != nil {
			return false
		}
	}
}
