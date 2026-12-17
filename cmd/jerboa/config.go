package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
)

// configKey is one setting of ~/.jerboa/config.toml that `jerboa config`
// reads and writes.
type configKey struct {
	// name is the key as the TOML file spells it, with its table.
	name string
	help string
	// field locates the setting in a loaded config.
	field func(*config.Config) *string
	// parse validates a value given on the command line and returns what to
	// store; nil stores the value as it was given.
	parse func(string) (string, error)
	// secret values are read from standard input, never printed in full.
	secret bool
	// launch settings reach the daemon only when jerboa starts it.
	launch bool
}

// configKeys are the settings `jerboa config` manages.
var configKeys = []configKey{
	{
		name:  "daemon.endpoint",
		help:  "daemon address the CLI dials: unix:///path/to.sock or tcp://host:port (JERBOA_HOST and --host override it)",
		field: func(c *config.Config) *string { return &c.Daemon.Endpoint },
		parse: parseConfigEndpoint,
	},
	{
		name:   "daemon.token",
		help:   "token the CLI authenticates to the daemon with, and gives a daemon it starts (JERBOA_AUTH_TOKEN overrides it)",
		field:  func(c *config.Config) *string { return &c.Daemon.Token },
		parse:  parseSecret("daemon.token"),
		secret: true,
		launch: true,
	},
	{
		name:   "daemon.jerboad_path",
		help:   "macOS and Windows: absolute path of the jerboad that `jerboa daemon start` runs (default: the one beside jerboa)",
		field:  func(c *config.Config) *string { return &c.Daemon.JerboadPath },
		parse:  parseJerboadPath,
		launch: true,
	},
	{
		name:   "daemon.metrics_addr",
		help:   "host:port the daemon serves Prometheus metrics on, e.g. 127.0.0.1:9090",
		field:  func(c *config.Config) *string { return &c.Daemon.MetricsAddr },
		parse:  parseHostPort("daemon.metrics_addr"),
		launch: true,
	},
	{
		name:   "daemon.ui_addr",
		help:   "host:port the daemon serves its dashboard on, e.g. 127.0.0.1:8080",
		field:  func(c *config.Config) *string { return &c.Daemon.UIAddr },
		parse:  parseHostPort("daemon.ui_addr"),
		launch: true,
	},
	{
		name:   "daemon.trace_addr",
		help:   "OTLP gRPC host:port the daemon exports traces to, e.g. localhost:4317",
		field:  func(c *config.Config) *string { return &c.Daemon.TraceAddr },
		parse:  parseHostPort("daemon.trace_addr"),
		launch: true,
	},
	{
		name:  "daemon.log_format",
		help:  "daemon log format: text or json",
		field: func(c *config.Config) *string { return &c.Daemon.LogFormat },
		parse: func(v string) (string, error) {
			switch f := strings.ToLower(v); f {
			case "text", "json":
				return f, nil
			}
			return "", fmt.Errorf("daemon.log_format must be text or json, got %q", v)
		},
		launch: true,
	},
	{
		name:   "daemon.observability_token",
		help:   "token that scraping metrics and opening the dashboard require (generated when either is enabled)",
		field:  func(c *config.Config) *string { return &c.Daemon.ObservabilityToken },
		parse:  parseSecret("daemon.observability_token"),
		secret: true,
		launch: true,
	},
}

// lookupConfigKey finds a key by its full name or, for the [daemon] table,
// by its name alone (endpoint, metrics_addr), in any case.
func lookupConfigKey(name string) (configKey, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, k := range configKeys {
		if n == k.name || "daemon."+n == k.name {
			return k, nil
		}
	}
	return configKey{}, fmt.Errorf("unknown config key %q (jerboa config list shows them)", name)
}

// display is how a stored value is shown: secrets masked.
func (k configKey) display(v string) string {
	if k.secret && v != "" {
		return maskSecret(v)
	}
	return v
}

// maskSecret hides a secret but its last four characters, and those too
// when it is short enough that four would give much of it away.
func maskSecret(v string) string {
	if len(v) < 16 {
		return "********"
	}
	return "********" + v[len(v)-4:]
}

func parseSecret(name string) func(string) (string, error) {
	return func(v string) (string, error) {
		if v == "" {
			return "", fmt.Errorf("%s: the value is empty; to remove it use jerboa config unset %s", name, name)
		}
		for _, r := range v {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return "", fmt.Errorf("%s must not contain spaces or control characters", name)
			}
		}
		return v, nil
	}
}

// parseConfigEndpoint accepts what the CLI can dial from any directory: a
// tcp:// host:port, or a Unix socket given by an absolute path (with or
// without unix://). A relative path would name a different socket in every
// working directory, and is almost always a typo.
func parseConfigEndpoint(v string) (string, error) {
	if err := api.ValidateEndpoint(v); err != nil {
		return "", fmt.Errorf("daemon.endpoint: %w", err)
	}
	if strings.HasPrefix(v, "tcp://") {
		return v, nil
	}
	if p := strings.TrimPrefix(v, "unix://"); !filepath.IsAbs(p) {
		return "", fmt.Errorf("daemon.endpoint must be unix:///absolute/path.sock or tcp://host:port, got %q", v)
	}
	return v, nil
}

// parseJerboadPath accepts the absolute path of an existing file: a path to
// nothing would only fail later, at the next `jerboa daemon start`.
func parseJerboadPath(v string) (string, error) {
	if !filepath.IsAbs(v) {
		return "", fmt.Errorf("daemon.jerboad_path must be an absolute path, got %q", v)
	}
	v = filepath.Clean(v)
	st, err := os.Stat(v)
	if err != nil {
		return "", fmt.Errorf("daemon.jerboad_path: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("daemon.jerboad_path: %s is not a regular file", v)
	}
	return v, nil
}

// checkLaunchConfig validates the launch settings a config file holds, as
// `jerboa config set` would have: one written by hand, or by an older jerboa,
// must not start a daemon that exits at once.
func checkLaunchConfig(cfg *config.Config) error {
	for _, k := range configKeys {
		if !k.launch || k.parse == nil || k.secret {
			continue
		}
		v := *k.field(cfg)
		if v == "" {
			continue
		}
		if _, err := k.parse(v); err != nil {
			return fmt.Errorf("%s: %w (fix it with jerboa config set %s VALUE, or jerboa config unset %s)",
				config.DefaultPath(), err, k.name, k.name)
		}
	}
	return nil
}

func parseHostPort(name string) func(string) (string, error) {
	return func(v string) (string, error) {
		_, port, err := net.SplitHostPort(v)
		if err != nil {
			return "", fmt.Errorf("%s must be host:port, e.g. 127.0.0.1:9090 (an empty host, as in :9090, listens on every interface), got %q", name, v)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("%s: port must be 1-65535, got %q", name, port)
		}
		return v, nil
	}
}

func configKeysHelp() string {
	var b strings.Builder
	for _, k := range configKeys {
		fmt.Fprintf(&b, "  %-28s %s\n", k.name, k.help)
	}
	return b.String()
}

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage jerboa configuration",
		Long: `Read and change ~/.jerboa/config.toml.

Keys:

` + configKeysHelp() + `
Keys of the [daemon] table may be given without "daemon.". The tokens are
read from standard input and never printed in full.`,
	}
	cmd.AddCommand(
		newConfigSetCmd(),
		newConfigGetCmd(),
		newConfigUnsetCmd(),
		newConfigListCmd(),
	)
	return cmd
}

func newConfigSetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Set a configuration value",
		Long: `Set a configuration value.

Keys:

` + configKeysHelp() + `
A token is read from the first line of standard input, so it stays out of the
process list and the shell history:

  printf '%s\n' "$TOKEN" | jerboa config set daemon.token -

The settings of the [daemon] table other than endpoint reach a daemon that
jerboa starts (macOS and Windows) the next time it
starts it: jerboa daemon restart. A Linux daemon run by systemd has its own
flags (sudo systemctl edit jerboad) and its own token (/etc/jerboa/daemon.env).`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := lookupConfigKey(args[0])
			if err != nil {
				return err
			}
			var value string
			switch {
			case key.secret && (len(args) == 1 || args[1] == "-"):
				if value, err = readTokenLine(cmd.InOrStdin(), "jerboa config set "+key.name+" -"); err != nil {
					return fmt.Errorf("%s: %w", key.name, err)
				}
			case key.secret:
				return fmt.Errorf("%s is read from standard input, not the command line, where other users and the shell history see it: printf '%%s\\n' \"$TOKEN\" | jerboa config set %s -", key.name, key.name)
			case len(args) == 1:
				return fmt.Errorf("config set %s needs a value", key.name)
			default:
				value = args[1]
			}
			stored, err := key.parse(value)
			if err != nil {
				return err
			}

			cfgPath := config.DefaultPath()
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			*key.field(cfg) = stored
			// Metrics and the dashboard refuse to start without a token, so
			// enabling them here creates it as `jerboa daemon start` would.
			if key.name == "daemon.metrics_addr" || key.name == "daemon.ui_addr" {
				ensureObservabilityToken(cfg)
				if cfg.Daemon.ObservabilityToken == "" {
					return fmt.Errorf("%s: could not generate the observability token it needs; nothing was changed", key.name)
				}
			}
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s = %s\n", key.name, key.display(stored))
			if hint := launchHint(key, runtime.GOOS, true); hint != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), hint)
			}
			return nil
		},
	}
}

// launchHint says when a changed setting reaches the daemon. On macOS and
// Windows jerboa starts the daemon and hands it the [daemon] settings; on
// Linux the daemon is a systemd service that jerboa never starts, so only
// the CLI's own use of a setting applies. set is false for config unset.
func launchHint(key configKey, goos string, set bool) string {
	if !key.launch {
		return ""
	}
	if goos != "linux" {
		return "Applies the next time jerboa starts the daemon: jerboa daemon restart"
	}
	if key.name == "daemon.token" && !set {
		return "The CLI no longer sends a token from the config file. The jerboad service keeps its own token " +
			"(/etc/jerboa/daemon.env): give the CLI that one with JERBOA_AUTH_TOKEN or jerboa config set daemon.token -."
	}
	if key.name == "daemon.token" {
		return "The CLI authenticates with it from now on. The jerboad service keeps its own token " +
			"(/etc/jerboa/daemon.env): both must match."
	}
	return "On Linux this does not reach the jerboad service, which jerboa does not start: give it the matching " +
		"flag with sudo systemctl edit jerboad, then sudo systemctl restart jerboad."
}

func newConfigGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <key>",
		Short: "Get a configuration value",
		Long:  "Print a configuration value; empty when it is not set. Tokens are masked.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := lookupConfigKey(args[0])
			if err != nil {
				return err
			}
			cfg, err := config.Load(config.DefaultPath())
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), key.display(*key.field(cfg)))
			return nil
		},
	}
}

func newConfigUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset <key>",
		Short: "Remove a configuration value, restoring its default",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := lookupConfigKey(args[0])
			if err != nil {
				return err
			}
			cfgPath := config.DefaultPath()
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			if *key.field(cfg) == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is not set\n", key.name)
				return nil
			}
			// The daemon refuses to serve metrics or the dashboard without
			// it, so it goes only with them.
			if key.name == "daemon.observability_token" && (cfg.Daemon.MetricsAddr != "" || cfg.Daemon.UIAddr != "") {
				return fmt.Errorf("daemon.observability_token is needed while daemon.metrics_addr or daemon.ui_addr is set: unset those first, or replace the token with jerboa config set daemon.observability_token -")
			}
			*key.field(cfg) = ""
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s unset\n", key.name)
			if hint := launchHint(key, runtime.GOOS, false); hint != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), hint)
			}
			return nil
		},
	}
}

func newConfigListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List every configuration key and its value",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(config.DefaultPath())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format, _ := cmd.Flags().GetString("output"); format == "json" {
				// Every key, unset ones as null; secrets masked as in the table.
				values := make(map[string]*string, len(configKeys))
				for _, k := range configKeys {
					var v *string
					if d := k.display(*k.field(cfg)); d != "" {
						v = &d
					}
					values[k.name] = v
				}
				return printJSON(out, values)
			}
			for _, k := range configKeys {
				v := k.display(*k.field(cfg))
				if v == "" {
					v = "(not set)"
				}
				fmt.Fprintf(out, "%s = %s\n", k.name, v)
			}
			return nil
		},
	}
}
