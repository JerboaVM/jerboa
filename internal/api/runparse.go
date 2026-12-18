package api

import (
	"fmt"
	"strconv"
	"strings"
)

func ParseHealthCheck(spec string) (HealthCheckSpec, error) {
	parts := strings.SplitN(spec, ":", 3)
	if len(parts) < 2 {
		return HealthCheckSpec{}, fmt.Errorf("health check format: tcp:PORT or http:PORT:/path")
	}
	hcType := strings.ToLower(parts[0])
	port, err := strconv.Atoi(parts[1])
	if err != nil {
		return HealthCheckSpec{}, fmt.Errorf("health check port must be a number: %w", err)
	}
	if port < 1 || port > 65535 {
		return HealthCheckSpec{}, fmt.Errorf("health check port must be 1-65535")
	}
	if hcType != "tcp" && hcType != "http" {
		return HealthCheckSpec{}, fmt.Errorf("health check type must be tcp or http, got %q", hcType)
	}
	hc := HealthCheckSpec{
		Type: hcType,
		Port: port,
	}
	if hcType == "http" && len(parts) == 3 {
		hc.Path = parts[2]
		if !strings.HasPrefix(hc.Path, "/") {
			hc.Path = "/" + hc.Path
		}
	}
	return hc, nil
}

func ParseRestartPolicy(spec string) (RestartSpec, error) {
	parts := strings.SplitN(spec, ":", 2)
	policy := strings.ToLower(parts[0])
	if policy != "never" && policy != "on-failure" && policy != "always" {
		return RestartSpec{}, fmt.Errorf("restart policy must be never, on-failure, or always, got %q", policy)
	}
	rs := RestartSpec{Policy: policy}
	if len(parts) == 2 && policy == "never" {
		return RestartSpec{}, fmt.Errorf("restart policy never takes no max-retries (got %q): a VM that is never restarted has no retries to count", spec)
	}
	if len(parts) == 2 {
		maxRetries, err := strconv.Atoi(parts[1])
		if err != nil {
			return RestartSpec{}, fmt.Errorf("restart max-retries must be a number: %w", err)
		}
		if maxRetries < 0 {
			return RestartSpec{}, fmt.Errorf("restart max-retries must be >= 0, got %d", maxRetries)
		}
		rs.MaxRetries = maxRetries
	}
	return rs, nil
}

// ParseVolumeMount splits a named volume mount, validating its guest path and mode.
func ParseVolumeMount(s string) (name, guest string, readOnly bool, err error) {
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || !strings.HasPrefix(parts[1], "/") {
		return "", "", false, fmt.Errorf("volume %q: expected name:/guestpath[:ro]", s)
	}
	if len(parts) == 3 && !strings.EqualFold(parts[2], "ro") {
		return "", "", false, fmt.Errorf("volume %q: mode must be ro", s)
	}
	return parts[0], parts[1], len(parts) == 3, nil
}

// RunVolume is one -v of jerboa run: a named volume, a host directory
// shared live with the VM (Host), or one copied into a volume of the VM's
// own (Host and Copy).
type RunVolume struct {
	// Source is the volume's name, or the host directory when Host is set.
	Source   string
	Guest    string
	ReadOnly bool
	// Host is set when Source names a host directory.
	Host bool
	Copy bool
}

// IsHostPath reports whether a -v source names a host directory rather
// than a volume: volume names never hold a separator or start with a dot
// or a tilde.
func IsHostPath(s string) bool {
	return strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") || strings.ContainsAny(s, `/\`)
}

// ParseRunVolume parses -v SOURCE:/guest[:MODES], MODES a comma-separated
// list of ro and copy. A SOURCE that is a host path is shared with the VM
// live, or copied into a volume of its own with copy. A Windows drive
// letter (C:\dir) is part of SOURCE.
func ParseRunVolume(s string) (RunVolume, error) {
	parts := strings.Split(s, ":")
	if len(parts) >= 3 && len(parts[0]) == 1 && isLetter(parts[0][0]) && (strings.HasPrefix(parts[1], `\`) || strings.HasPrefix(parts[1], "/")) {
		parts = append([]string{parts[0] + ":" + parts[1]}, parts[2:]...)
	}
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || !strings.HasPrefix(parts[1], "/") {
		return RunVolume{}, fmt.Errorf("volume %q: expected name:/guestpath[:ro], ./dir:/guestpath[:ro] or ./dir:/guestpath:copy", s)
	}
	v := RunVolume{Source: parts[0], Guest: parts[1], Host: IsHostPath(parts[0])}
	if len(parts) == 3 {
		for _, m := range strings.Split(parts[2], ",") {
			switch strings.ToLower(m) {
			case "ro":
				v.ReadOnly = true
			case "copy":
				v.Copy = true
			default:
				return RunVolume{}, fmt.Errorf("volume %q: mode must be ro, copy or ro,copy", s)
			}
		}
	}
	if !v.Host && v.Copy {
		return RunVolume{}, fmt.Errorf("volume %q: copy takes a host folder (./dir, /abs/dir), not a volume name", s)
	}
	return v, nil
}

// ParseSharedFolder parses a host folder shared live, DIR:/guest[:ro], as
// a compose file names one: no copy, and DIR as written (the caller makes
// it absolute).
func ParseSharedFolder(s string) (SharedFolderSpec, error) {
	v, err := ParseRunVolume(s)
	if err != nil {
		return SharedFolderSpec{}, err
	}
	if !v.Host {
		return SharedFolderSpec{}, fmt.Errorf("volume %q: not a host folder", s)
	}
	if v.Copy {
		return SharedFolderSpec{}, fmt.Errorf("volume %q: copy is for jerboa run, which reads the folder; a compose file shares it live with DIR:/path[:ro]", s)
	}
	return SharedFolderSpec{HostPath: v.Source, GuestPath: v.Guest, ReadOnly: v.ReadOnly}, nil
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
