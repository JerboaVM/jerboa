package image

import (
	"fmt"
	"path"
	"strconv"
	"strings"
)

// MaxForkProcesses bounds [program] fork: the kernel keeps one entry per
// process in a table, and a server that forks a worker per connection
// needs its connection limit plus a few, not more.
const MaxForkProcesses = 65536

// Process is how the image's program runs, besides its path, arguments and
// environment: written into the kernel's manifest by burrow mkfs.
type Process struct {
	// User is "UID:GID", numeric, the user and group the program starts
	// as. Empty is root (0:0).
	User string
	// Cwd is the absolute directory the program starts in. Empty is /.
	Cwd string
	// Fork is the most processes that may exist at once, the first
	// included: the kernel's fork capability (fork without exec). 0 is a
	// program that cannot fork, as before the capability existed.
	Fork int
}

// Validate checks p before it reaches burrow: it comes from a
// unikernel.toml and from the build request, both outside input.
func (p Process) Validate() error {
	if p.User != "" {
		if err := validateUser(p.User); err != nil {
			return fmt.Errorf("program.user: %w", err)
		}
	}
	if p.Cwd != "" {
		if !strings.HasPrefix(p.Cwd, "/") || path.Clean(p.Cwd) != p.Cwd {
			return fmt.Errorf("program.cwd: must be a clean absolute path, got %q", p.Cwd)
		}
	}
	if p.Fork < 0 || p.Fork == 1 || p.Fork > MaxForkProcesses {
		return fmt.Errorf("program.fork: the most processes at once, 2 to %d (0 for none), got %d", MaxForkProcesses, p.Fork)
	}
	return nil
}

// validateUser accepts "UID:GID", two decimal 32-bit numbers: names would
// need the image's /etc/passwd, which the kernel never reads.
func validateUser(u string) error {
	uid, gid, ok := strings.Cut(u, ":")
	if !ok {
		return fmt.Errorf("must be UID:GID (numbers, e.g. 999:999), got %q", u)
	}
	for _, n := range []string{uid, gid} {
		if n == "" || strings.TrimLeft(n, "0123456789") != "" {
			return fmt.Errorf("must be UID:GID (numbers, e.g. 999:999), got %q", u)
		}
		if _, err := strconv.ParseUint(n, 10, 32); err != nil {
			return fmt.Errorf("must be UID:GID with 32-bit numbers, got %q", u)
		}
	}
	return nil
}

// burrowArgs is p as burrow mkfs flags.
func (p Process) burrowArgs() []string {
	var args []string
	if p.User != "" {
		args = append(args, "--user", p.User)
	}
	if p.Cwd != "" {
		args = append(args, "--cwd", p.Cwd)
	}
	if p.Fork > 1 {
		args = append(args, "--fork", strconv.Itoa(p.Fork))
	}
	return args
}
