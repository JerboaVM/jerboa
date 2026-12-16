package main

import (
	"bytes"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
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
	require.NoError(t, root.Execute())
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
	require.NoError(t, cmd.RunE(cmd, nil))
	require.Contains(t, buf.String(), "not running")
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
