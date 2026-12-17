package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/config"
)

func daemonSubcommand(t *testing.T, name string) *cobra.Command {
	t.Helper()
	for _, c := range newDaemonCmd().Commands() {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("daemon subcommand %q not found", name)
	return nil
}

func TestDaemonCmd_Structure(t *testing.T) {
	names := map[string]bool{}
	for _, c := range newDaemonCmd().Commands() {
		names[c.Name()] = true
	}
	require.Equal(t, map[string]bool{"start": true, "stop": true, "restart": true, "status": true, "logs": true,
		"dial-stdio": true}, names, "the daemon group manages the native daemon only")
}

func TestDaemonWindowsOnly_ErrorsOffWindows(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("managed lifecycle is exercised by platform-specific tests")
	}
	for _, name := range []string{"start", "stop", "restart"} {
		cmd := daemonSubcommand(t, name)
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		err := cmd.RunE(cmd, nil)
		require.Error(t, err, name)
		// The answer says how to do it on Linux, not only that it cannot.
		require.Contains(t, err.Error(), "sudo systemctl "+name+" jerboad", name)
		require.Contains(t, err.Error(), "jerboa daemon status", name)
	}
}

// The docs promise `jerboa daemon status` on every platform: it must be
// reachable from the root command, and honor --host like every command.
func TestDaemonStatus_FromTheRootCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("on Windows the root command starts the native daemon first")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JERBOA_HOST", "")
	t.Setenv("JERBOA_AUTH_TOKEN", "")
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"--host", "tcp://127.0.0.1:1", "daemon", "status"})
	err := root.Execute()
	require.Equal(t, exitStatus(1), err, "a daemon that does not answer is a failed status")
	require.Contains(t, buf.String(), "not running (tcp://127.0.0.1:1)")
}

func TestDaemonStatus_NotRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("JERBOA_HOST", "tcp://127.0.0.1:0") // nothing is listening
	t.Setenv("JERBOA_AUTH_TOKEN", "")

	cmd := daemonSubcommand(t, "status")
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	require.Equal(t, exitStatus(1), cmd.RunE(cmd, nil))
	require.Contains(t, buf.String(), "not running")
}

// Flags that start and restart persist in config.toml are checked as
// `jerboa config set` checks the same keys, before anything is stopped or
// written: a value the daemon refuses would leave it unable to start.
func TestDaemonStartRefusesFlagsConfigSetRefuses(t *testing.T) {
	for _, args := range [][]string{
		{"--log-format", "yaml"},
		{"--metrics-addr", "9090"},
		{"--ui-addr", "127.0.0.1:http"},
		{"--trace-addr", "localhost"},
	} {
		for _, action := range []string{"start", "restart"} {
			t.Run(action+" "+strings.Join(args, "="), func(t *testing.T) {
				home := fdIsolate(t)
				res := fdExec(t, "", append([]string{"daemon", action}, args...)...)
				require.Error(t, res.err)
				require.Contains(t, res.err.Error(), args[0])
				require.NotContains(t, res.err.Error(), "systemctl", "the flag is refused before anything else")
				_, err := os.Stat(lfConfigPath(home))
				require.ErrorIs(t, err, os.ErrNotExist, "a refused value was written")
			})
		}
	}
	// What config set stores is what start stores: the format in lower case.
	fdIsolate(t)
	opts, err := daemonOpts{logFormat: "JSON"}.validate()
	require.NoError(t, err)
	require.Equal(t, "json", opts.logFormat)
}

// A config.toml that already holds a value the daemon refuses (written by
// hand or by an older jerboa) stops start with the key and how to fix it,
// instead of a daemon that exits at once.
func TestDaemonStartRefusesAnInvalidStoredSetting(t *testing.T) {
	if !nativeLifecycle() {
		t.Skip("on Linux jerboad is a systemd service that does not read config.toml")
	}
	home := fdIsolate(t)
	require.NoError(t, config.Save(lfConfigPath(home), &config.Config{Daemon: config.DaemonConfig{LogFormat: "yaml"}}))
	res := fdExec(t, "", "daemon", "start")
	require.Error(t, res.err)
	require.Contains(t, res.err.Error(), "daemon.log_format")
	require.Contains(t, res.err.Error(), "jerboa config unset daemon.log_format")
}

func TestDaemonLogs_Missing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	cmd := daemonSubcommand(t, "logs")
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	if runtime.GOOS == "linux" {
		// There is no launch log on Linux: the daemon is a service, and the
		// answer names where its log is instead of a command that is not there.
		require.Contains(t, err.Error(), "journalctl -u jerboad")
		require.NotContains(t, err.Error(), "jerboa daemon start")
		return
	}
	require.Contains(t, err.Error(), "no log yet")
}

func TestErrLogsOnLinux(t *testing.T) {
	require.Contains(t, errLogsOnLinux().Error(), "journalctl -u jerboad")
}

func TestDaemonLogPath(t *testing.T) {
	require.Contains(t, daemonLogPath(), filepath.Join(".jerboa", "jerboad.log"))
}
