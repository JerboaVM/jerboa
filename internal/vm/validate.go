//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// logicalNetworkNameRe matches the name of the network a VM joins.
var logicalNetworkNameRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)

// memoryRe matches QEMU memory strings: a positive integer with an optional
// binary unit suffix (e.g. "512", "256M", "1G", "2GiB").
var memoryRe = regexp.MustCompile(`^[1-9][0-9]*([KkMmGgTt]i?[Bb]?)?$`)

// envKeyRe matches a valid environment variable name.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// hasBootArgUnsafe reports whether s contains whitespace or control characters,
// which a volume label or a guest path cannot hold: they reach the guest in
// Spark's "mounts" firmware file, one LABEL:/path per line.
func hasBootArgUnsafe(s string) bool {
	return strings.ContainsAny(s, " \t\r\n\v\f\x00")
}

// checkEnvValue refuses a value the program's environment cannot carry. The
// environment reaches the guest in Spark's "env" firmware file, one
// KEY=VALUE per line, which Spark hands to the kernel as text: spaces, tabs
// and any other character travel, a line break or a NUL does not. The error
// names the variable, never the value: it may be a secret.
func checkEnvValue(key, val string) error {
	if strings.ContainsAny(val, "\r\n") {
		return fmt.Errorf("environment variable %s: its value holds a line break, which the program's environment cannot carry "+
			"(it reaches the VM one variable per line); a value on several lines reaches an image's configuration files "+
			"only through a variable the image declares multiline", key)
	}
	if strings.IndexByte(val, 0) >= 0 {
		return fmt.Errorf("environment variable %s: its value holds a NUL byte", key)
	}
	if !utf8.ValidString(val) {
		return fmt.Errorf("environment variable %s: its value is not valid UTF-8", key)
	}
	return nil
}

// validateVMConfig checks user-supplied VM configuration before it is turned
// into a QEMU command line. It validates the syntactic shape of network, memory
// and address fields so malformed input fails fast with a descriptive error
// naming the offending field, instead of producing a cryptic QEMU error.
//
// It deliberately does not touch the filesystem: image and volume paths are
// resolved and existence-checked by the image store layer before reaching here.
func validateVMConfig(cfg Config) error {
	if len(cfg.NetworkAliases) > 64 {
		return fmt.Errorf("at most 64 network aliases")
	}
	for _, alias := range cfg.NetworkAliases {
		if len(alias) == 0 || len(alias) > 253 {
			return fmt.Errorf("invalid network alias")
		}
		for _, r := range alias {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' && r != '.' {
				return fmt.Errorf("invalid network alias")
			}
		}
	}
	if cfg.ImagePath == "" {
		return fmt.Errorf("validate config: ImagePath is required")
	}

	if cfg.Memory == "" {
		return fmt.Errorf("validate config: Memory is required (e.g. 256M, 1G)")
	}
	if !memoryRe.MatchString(cfg.Memory) {
		return fmt.Errorf("validate config: Memory %q is invalid (want a size like 256M or 1G)", cfg.Memory)
	}

	if cfg.CPUs < 0 {
		return fmt.Errorf("validate config: CPUs must be >= 0, got %d", cfg.CPUs)
	}
	if cfg.CPUShares > 10000 {
		return fmt.Errorf("CPU weight (--cpu-shares) %d is out of range: want 1-10000", cfg.CPUShares)
	}
	if err := validateDiskIO(cfg); err != nil {
		return err
	}

	if cfg.NetworkName != "" && !logicalNetworkNameRe.MatchString(cfg.NetworkName) {
		return fmt.Errorf("validate config: NetworkName %q is invalid (1-128 chars, [a-zA-Z0-9_.:-])", cfg.NetworkName)
	}

	if hc := cfg.HealthCheck; hc != nil {
		if (hc.Type != "tcp" && hc.Type != "http") || hc.Port < 1 || hc.Port > 65535 {
			return fmt.Errorf("invalid health check: expected tcp/http and port 1-65535")
		}
		// Zero means the default. A negative interval makes time.NewTicker
		// panic in the probe's goroutine, which takes the daemon down.
		if hc.Interval < 0 || hc.Interval > maxHealthInterval {
			return fmt.Errorf("invalid health check: interval must be between 0 and %s", maxHealthInterval)
		}
		if hc.Timeout < 0 || hc.Timeout > maxHealthTimeout {
			return fmt.Errorf("invalid health check: timeout must be between 0 and %s", maxHealthTimeout)
		}
		if hc.Retries < 0 || hc.Retries > maxHealthRetries {
			return fmt.Errorf("invalid health check: retries must be between 0 and %d", maxHealthRetries)
		}
	}
	for i, pm := range cfg.PortMaps {
		if pm.Protocol != "" && pm.Protocol != ProtocolTCP && pm.Protocol != ProtocolUDP {
			return fmt.Errorf("validate config: PortMaps[%d] protocol %q invalid (want tcp or udp)", i, pm.Protocol)
		}
		if pm.HostPort == 0 || pm.GuestPort == 0 {
			return fmt.Errorf("validate config: PortMaps[%d] host and guest ports must be 1-65535", i)
		}
	}

	if cfg.IPAddress != "" && net.ParseIP(cfg.IPAddress) == nil {
		return fmt.Errorf("validate config: IPAddress %q is not a valid IP", cfg.IPAddress)
	}
	if cfg.GatewayIP != "" && net.ParseIP(cfg.GatewayIP) == nil {
		return fmt.Errorf("validate config: GatewayIP %q is not a valid IP", cfg.GatewayIP)
	}
	if cfg.SubnetMask != "" {
		mask, err := strconv.Atoi(cfg.SubnetMask)
		if err != nil || mask < 0 || mask > 32 {
			return fmt.Errorf("validate config: SubnetMask %q is invalid (want 0-32)", cfg.SubnetMask)
		}
	}

	for i, kv := range cfg.Env {
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("validate config: Env[%d] %q must be KEY=VALUE", i, kv)
		}
		if !envKeyRe.MatchString(key) {
			return fmt.Errorf("validate config: Env[%d] key %q is invalid (want [A-Za-z_][A-Za-z0-9_]*)", i, key)
		}
		if err := checkEnvValue(key, val); err != nil {
			return err
		}
	}

	for i, vol := range cfg.Volumes {
		if vol.DiskPath == "" {
			return fmt.Errorf("validate config: Volumes[%d] DiskPath is required", i)
		}
		// The label reaches the guest in Spark's "mounts" firmware file as
		// LABEL:/path, one per line, so ':' and line breaks cannot be in it.
		// A dot can: volume names allow one ("pg-17.12"), and the volume is
		// formatted with its name as the label.
		if hasBootArgUnsafe(vol.Label) || strings.ContainsAny(vol.Label, "=:") {
			return fmt.Errorf("validate config: Volumes[%d] Label %q must not contain whitespace, control characters, '=' or ':'", i, vol.Label)
		}
		if vol.GuestPath != "" && (!strings.HasPrefix(vol.GuestPath, "/") || hasBootArgUnsafe(vol.GuestPath)) {
			return fmt.Errorf("validate config: Volumes[%d] GuestPath %q must be an absolute path without whitespace or control characters", i, vol.GuestPath)
		}
	}

	for i, share := range cfg.SharedFolders {
		if !filepath.IsAbs(share.HostPath) || strings.ContainsAny(share.HostPath, "\x00\n\r") {
			return fmt.Errorf("validate config: SharedFolders[%d] HostPath %q must be an absolute path", i, share.HostPath)
		}
		// The guest path reaches the guest in Spark's "mounts" file as
		// virtfs<N>:/path, one per line.
		if !strings.HasPrefix(share.GuestPath, "/") || hasBootArgUnsafe(share.GuestPath) {
			return fmt.Errorf("validate config: SharedFolders[%d] GuestPath %q must be an absolute path without whitespace or control characters", i, share.GuestPath)
		}
	}

	return nil
}
