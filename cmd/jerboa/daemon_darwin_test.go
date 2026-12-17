package main

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeSparkLaunchArgs(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "spark & hvf")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("JERBOA_SPARK_BIN", bin)
	t.Setenv("JERBOA_SPARK_SECURITY", filepath.Join(dir, "policy.json"))
	args, err := nativeSparkArgs(dir)
	require.NoError(t, err)
	require.NotContains(t, args, "--hypervisor")
	require.Contains(t, args, "<string>--spark-bin</string><string>"+xmlText(bin))
	require.Contains(t, args, "spark &amp; hvf")
	require.Contains(t, args, "<string>--spark-security</string>")
	require.NotContains(t, args, "firecracker")
	require.NotContains(t, args, "--qemu")
	t.Setenv("JERBOA_SPARK_BIN", filepath.Join(dir, "missing"))
	_, err = nativeSparkArgs(dir)
	require.ErrorContains(t, err, "executable missing")
}

func TestNativeLifecycleRefusesRemoteOverride(t *testing.T) {
	for _, action := range []string{"start", "stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("JERBOA_HOST", "")
			root := newRootCmd()
			root.SetArgs([]string{"--host", "tcp://127.0.0.1:1", "daemon", action})
			require.ErrorContains(t, root.Execute(), "requires the default local socket")
		})
	}
}

func TestNativeLaunchdEscapesXML(t *testing.T) {
	require.Equal(t, "a&lt;&amp;&#34;b", xmlText("a<&\"b"))
}

// fakeAccountHome makes acct the home of the account in the user database.
func fakeAccountHome(t *testing.T, acct string) {
	t.Helper()
	prev := accountHome
	accountHome = func() (string, error) { return acct, nil }
	t.Cleanup(func() { accountHome = prev })
}

// The daemon of the account's own home keeps the label Jerboa Desktop uses;
// a daemon started with any other HOME gets one of its own, stable for that
// home, so it never replaces or stops the user's daemon.
func TestNativeLabelSeparatesOtherHomes(t *testing.T) {
	acct := t.TempDir()
	fakeAccountHome(t, acct)

	label, err := nativeLabel(acct)
	require.NoError(t, err)
	require.Equal(t, nativeService, label)
	label, err = nativeLabel(acct + "/")
	require.NoError(t, err)
	require.Equal(t, nativeService, label)

	// The same directory through a symbolic link is the same home.
	link := filepath.Join(t.TempDir(), "home-link")
	require.NoError(t, os.Symlink(acct, link))
	label, err = nativeLabel(link)
	require.NoError(t, err)
	require.Equal(t, nativeService, label)

	other := t.TempDir()
	label, err = nativeLabel(other)
	require.NoError(t, err)
	require.NotEqual(t, nativeService, label)
	require.True(t, strings.HasPrefix(label, nativeService+".home-"), label)
	again, err := nativeLabel(other)
	require.NoError(t, err)
	require.Equal(t, label, again, "stop and restart must find the daemon start created")
	third, err := nativeLabel(t.TempDir())
	require.NoError(t, err)
	require.NotEqual(t, label, third)
}

// plistDoc is the part of a launchd plist the tests read.
type plistDoc struct {
	Dict struct {
		Items []plistItem `xml:",any"`
	} `xml:"dict"`
}

type plistItem struct {
	XMLName xml.Name
	Value   string      `xml:",chardata"`
	Strings []string    `xml:"string"`
	Keys    []string    `xml:"key"`
	Items   []plistItem `xml:",any"`
}

// parsePlist returns the job's label, program arguments and environment.
func parsePlist(t *testing.T, data string) (label string, args []string, env map[string]string) {
	t.Helper()
	var doc plistDoc
	require.NoError(t, xml.Unmarshal([]byte(data), &doc), "the plist must be well-formed XML")
	items := doc.Dict.Items
	env = map[string]string{}
	for i := 0; i+1 < len(items); i += 2 {
		require.Equal(t, "key", items[i].XMLName.Local)
		val := items[i+1]
		switch items[i].Value {
		case "Label":
			label = val.Value
		case "ProgramArguments":
			args = val.Strings
		case "EnvironmentVariables":
			require.Len(t, val.Strings, len(val.Keys))
			for j, k := range val.Keys {
				env[k] = val.Strings[j]
			}
		}
	}
	return label, args, env
}

func TestNativeLaunchdPlistPinsTheEnvironment(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a <home> & more")
	job := launchdJob{
		label:    nativeService + ".home-0123456789ab",
		bin:      "/Applications/Jerboa/jerboad",
		endpoint: "unix://" + filepath.Join(home, ".jerboa", "jerboad.sock"),
		home:     home,
		args:     "<string>--spark-bin</string><string>/opt/homebrew/bin/spark</string>",
		token:    "tok&en",
		obsToken: "obs<token>",
		log:      filepath.Join(home, ".jerboa", "jerboad.log"),
	}
	data := job.plist()
	label, args, env := parsePlist(t, data)
	require.Equal(t, job.label, label)
	require.Equal(t, []string{job.bin, "--host", job.endpoint, "--spark-bin", "/opt/homebrew/bin/spark"}, args)
	require.Equal(t, home, env["HOME"], "launchd must not start jerboad with the account's home")
	require.Equal(t, "tok&en", env["JERBOA_AUTH_TOKEN"])
	require.Equal(t, "obs<token>", env["JERBOA_OBSERVABILITY_TOKEN"])
	require.Contains(t, env, "PATH")

	job.obsToken = ""
	_, _, env = parsePlist(t, job.plist())
	require.NotContains(t, env, "JERBOA_OBSERVABILITY_TOKEN")

	// launchd itself must accept it.
	if plutil, err := exec.LookPath("plutil"); err == nil {
		path := filepath.Join(t.TempDir(), "job.plist")
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		out, err := exec.Command(plutil, "-lint", path).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
}
