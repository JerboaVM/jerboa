package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/config"
)

func TestConfigSetGetRoundTrip(t *testing.T) {
	for _, tc := range []struct{ key, value, stored, shown string }{
		{"daemon.endpoint", "tcp://10.0.0.5:7890", "tcp://10.0.0.5:7890", "tcp://10.0.0.5:7890"},
		{"daemon.endpoint", "unix:///run/jerboad.sock", "unix:///run/jerboad.sock", "unix:///run/jerboad.sock"},
		{"endpoint", "/run/jerboad.sock", "/run/jerboad.sock", "/run/jerboad.sock"},
		{"daemon.trace_addr", "localhost:4317", "localhost:4317", "localhost:4317"},
		{"LOG_FORMAT", "JSON", "json", "json"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.HasPrefix(tc.value, "/") {
				t.Skip("a POSIX path is not absolute on Windows")
			}
			home := fdIsolate(t)
			res := fdExec(t, "", "config", "set", tc.key, tc.value)
			require.NoError(t, res.err)
			name := tc.key
			if !strings.HasPrefix(strings.ToLower(name), "daemon.") {
				name = "daemon." + strings.ToLower(name)
			}
			assert.Equal(t, name+" = "+tc.shown+"\n", res.stdout)

			cfg, err := config.Load(lfConfigPath(home))
			require.NoError(t, err)
			k, err := lookupConfigKey(tc.key)
			require.NoError(t, err)
			assert.Equal(t, tc.stored, *k.field(cfg))

			res = fdExec(t, "", "config", "get", tc.key)
			require.NoError(t, res.err)
			assert.Equal(t, tc.shown+"\n", res.stdout)
		})
	}
}

// daemon.jerboad_path is stored clean, and must name a file that exists.
func TestConfigSetJerboadPath(t *testing.T) {
	home := fdIsolate(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "jerboad")
	require.NoError(t, os.WriteFile(bin, []byte("x"), 0o700))
	res := fdExec(t, "", "config", "set", "daemon.jerboad_path", filepath.Join(dir, "sub", "..", "jerboad"))
	require.NoError(t, res.err)
	cfg, err := config.Load(lfConfigPath(home))
	require.NoError(t, err)
	assert.Equal(t, bin, cfg.Daemon.JerboadPath)

	for _, bad := range []string{filepath.Join(dir, "missing"), dir} {
		home := fdIsolate(t)
		res := fdExec(t, "", "config", "set", "daemon.jerboad_path", bad)
		fdRequireCleanFailure(t, res)
		_, err := os.Stat(lfConfigPath(home))
		require.ErrorIs(t, err, os.ErrNotExist, "a refused value was written")
	}
}

// A value the daemon or the client could not use is refused before anything
// is written.
func TestConfigSetRefusesInvalidValues(t *testing.T) {
	for _, args := range [][]string{
		{"daemon.endpoint", "http://host:80"},
		{"daemon.endpoint", "tcp://host"},
		{"daemon.endpoint", "unix://"},
		{"daemon.endpoint", "bogus"},
		{"daemon.endpoint", "unix://relative/d.sock"},
		{"daemon.metrics_addr", "9090"},
		{"daemon.metrics_addr", ":0"},
		{"daemon.ui_addr", "127.0.0.1:http"},
		{"daemon.trace_addr", ""},
		{"daemon.log_format", "xml"},
		{"daemon.jerboad_path", "bin/jerboad"},
		{"daemon.distro", "Ubuntu"},
		{"daemon.backend", "wsl"},
		{"daemon.endpoint"},
	} {
		t.Run(strings.Join(args, "="), func(t *testing.T) {
			home := fdIsolate(t)
			res := fdExec(t, "", append([]string{"config", "set"}, args...)...)
			fdRequireCleanFailure(t, res)
			_, err := os.Stat(lfConfigPath(home))
			require.ErrorIs(t, err, os.ErrNotExist, "a refused value was written")
		})
	}
}

// Tokens come from standard input, are written owner-only and are never
// printed in full by set, get or list.
func TestConfigSecretsStayPrivate(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	for _, key := range []string{"daemon.token", "daemon.observability_token"} {
		t.Run(key, func(t *testing.T) {
			home := fdIsolate(t)

			res := fdExec(t, "", "config", "set", key, token)
			fdRequireCleanFailure(t, res, "standard input")
			assert.NotContains(t, res.stdout+res.stderr+res.err.Error(), token)
			_, err := os.Stat(lfConfigPath(home))
			require.ErrorIs(t, err, os.ErrNotExist)

			res = fdExec(t, "", "config", "set", key)
			fdRequireCleanFailure(t, res, "standard input is empty", "| jerboa config set "+key+" -")
			assert.NotContains(t, res.err.Error(), "jerboa login")

			res = fdExec(t, "with space\n", "config", "set", key, "-")
			fdRequireCleanFailure(t, res, "spaces")

			res = fdExec(t, token+"\n", "config", "set", key, "-")
			require.NoError(t, res.err)
			assert.Equal(t, key+" = ********cdef\n", res.stdout)
			cfg, err := config.Load(lfConfigPath(home))
			require.NoError(t, err)
			k, err := lookupConfigKey(key)
			require.NoError(t, err)
			assert.Equal(t, token, *k.field(cfg))
			if runtime.GOOS != "windows" {
				info, err := os.Stat(lfConfigPath(home))
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			}

			for _, args := range [][]string{{"config", "get", key}, {"config", "list"}} {
				res = fdExec(t, "", args...)
				require.NoError(t, res.err)
				assert.Contains(t, res.stdout, "********cdef")
				assert.NotContains(t, res.stdout+res.stderr, token, "%v printed the token", args)
			}
		})
	}
}

// Metrics and the dashboard refuse to start without a token, so enabling
// either creates one, as `jerboa daemon start --metrics-addr` does.
func TestConfigSetMetricsAddrCreatesTheObservabilityToken(t *testing.T) {
	home := fdIsolate(t)
	res := fdExec(t, "", "config", "set", "metrics_addr", "127.0.0.1:9090")
	require.NoError(t, res.err)
	assert.Equal(t, "daemon.metrics_addr = 127.0.0.1:9090\n", res.stdout)
	cfg, err := config.Load(lfConfigPath(home))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9090", cfg.Daemon.MetricsAddr)
	assert.Len(t, cfg.Daemon.ObservabilityToken, 64)
	assert.NotContains(t, res.stdout+res.stderr, cfg.Daemon.ObservabilityToken)
}

func TestConfigUnsetAndList(t *testing.T) {
	home := fdIsolate(t)
	lfWrite(t, lfConfigPath(home), "[daemon]\nendpoint = \"tcp://10.0.0.5:7890\"\nlog_format = \"json\"\ntrace_addr = \"otel:4317\"\n")

	res := fdExec(t, "", "config", "list")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "daemon.log_format = json\n")
	assert.Contains(t, res.stdout, "daemon.endpoint = tcp://10.0.0.5:7890\n")
	assert.Contains(t, res.stdout, "daemon.token = (not set)\n")
	assert.Equal(t, len(configKeys), strings.Count(res.stdout, "\n"))

	// --output json: every key, an unset one as null.
	res = fdExec(t, "", "--output", "json", "config", "list")
	require.NoError(t, res.err)
	var values map[string]*string
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &values), res.stdout)
	assert.Len(t, values, len(configKeys))
	require.NotNil(t, values["daemon.endpoint"])
	assert.Equal(t, "tcp://10.0.0.5:7890", *values["daemon.endpoint"])
	assert.Nil(t, values["daemon.token"])

	for _, key := range []string{"log_format", "endpoint"} {
		res = fdExec(t, "", "config", "unset", key)
		require.NoError(t, res.err)
	}
	res = fdExec(t, "", "config", "unset", "daemon.token")
	require.NoError(t, res.err)
	assert.Equal(t, "daemon.token is not set\n", res.stdout)

	cfg, err := config.Load(lfConfigPath(home))
	require.NoError(t, err)
	assert.Empty(t, cfg.Daemon.LogFormat)
	assert.Empty(t, cfg.Daemon.Endpoint)
	assert.Equal(t, "otel:4317", cfg.Daemon.TraceAddr, "unset removed another key")

	res = fdExec(t, "", "config", "get", "daemon.log_format")
	require.NoError(t, res.err)
	assert.Equal(t, "\n", res.stdout)
	res = fdExec(t, "", "config", "get", "daemon.endpoint")
	require.NoError(t, res.err)
	assert.Equal(t, "\n", res.stdout)
}

// Only enabling metrics or the dashboard creates the observability token:
// setting another key leaves a hand-edited file as it is.
func TestConfigSetOtherKeysDoNotCreateTheObservabilityToken(t *testing.T) {
	home := fdIsolate(t)
	lfWrite(t, lfConfigPath(home), "[daemon]\nmetrics_addr = \"127.0.0.1:9090\"\n")
	res := fdExec(t, "", "config", "set", "daemon.endpoint", "tcp://10.0.0.5:7890")
	require.NoError(t, res.err)
	assert.Empty(t, res.stderr)
	cfg, err := config.Load(lfConfigPath(home))
	require.NoError(t, err)
	assert.Empty(t, cfg.Daemon.ObservabilityToken)
}

// The observability token cannot be removed while metrics or the dashboard
// need it: the daemon would refuse to start.
func TestConfigUnsetObservabilityTokenWhileItIsNeeded(t *testing.T) {
	home := fdIsolate(t)
	original := "[daemon]\nui_addr = \"127.0.0.1:8080\"\nobservability_token = \"0123456789abcdef0123456789abcdef\"\n"
	path := lfWrite(t, lfConfigPath(home), original)

	res := fdExec(t, "", "config", "unset", "observability_token")
	fdRequireCleanFailure(t, res, "daemon.ui_addr")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))

	require.NoError(t, fdExec(t, "", "config", "unset", "ui_addr").err)
	require.NoError(t, fdExec(t, "", "config", "unset", "observability_token").err)
	cfg, err := config.Load(path)
	require.NoError(t, err)
	assert.Empty(t, cfg.Daemon.UIAddr)
	assert.Empty(t, cfg.Daemon.ObservabilityToken)
}

// On Linux jerboa never starts the daemon, so the hint after config set must
// not send the user to `jerboa daemon restart`, which does not apply there.
func TestLaunchHintPerPlatform(t *testing.T) {
	byName := map[string]configKey{}
	for _, k := range configKeys {
		byName[k.name] = k
	}
	require.Empty(t, launchHint(byName["daemon.endpoint"], "linux", true))
	require.Empty(t, launchHint(byName["daemon.endpoint"], "darwin", true))
	for _, goos := range []string{"darwin", "windows"} {
		require.Contains(t, launchHint(byName["daemon.token"], goos, true), "jerboa daemon restart")
	}
	tok := launchHint(byName["daemon.token"], "linux", true)
	require.NotContains(t, tok, "jerboa daemon")
	require.Contains(t, tok, "/etc/jerboa/daemon.env")
	metrics := launchHint(byName["daemon.metrics_addr"], "linux", true)
	require.NotContains(t, metrics, "jerboa daemon")
	require.Contains(t, metrics, "systemctl edit jerboad")
	unset := launchHint(byName["daemon.token"], "linux", false)
	require.NotContains(t, unset, "from now on")
	require.Contains(t, unset, "no longer sends")
}
