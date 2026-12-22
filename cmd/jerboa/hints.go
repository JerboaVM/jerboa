package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/AitorConS/jerboa/internal/hypervisor"
)

// guestHint maps a known guest failure message to an explanation of what it
// means in a unikernel and how to fix it. The Jerboa kernel runs a single
// process and its error strings are terse; matching them here turns "google the panic"
// into an inline explanation.
type guestHint struct {
	// pattern is matched as a case-insensitive substring of the serial output.
	pattern string
	// hint explains the cause and the fix, shown to the user on stderr.
	hint string
	// onlyIfFailed marks a signature that is also printed by healthy
	// programs: many probe for an optional system call and fall back when it
	// is missing. It only explains a failure once the program has stopped
	// with an error, so it is not shown for a VM that is still running or
	// whose program exited with status 0.
	onlyIfFailed bool
}

// guestHintTable lists the known failure signatures, most specific first: the
// first pattern that matches a given log wins over later, more generic ones
// (e.g. "popen failure: Cannot allocate memory" must explain fork/exec, not OOM).
var guestHintTable = []guestHint{
	{
		pattern: "popen failure",
		hint: "The program tried to launch a child process (fork/exec). The Jerboa kernel has no exec,\n" +
			"so anything that runs another program (initdb, entrypoint scripts, process managers)\n" +
			"cannot run: use a package that ships the pre-computed result (e.g. an initialized\n" +
			"data directory) or a program that does the work in-process. A server that only\n" +
			"forks copies of itself can ask for fork with [program] fork = N in unikernel.toml.",
	},
	{
		pattern: "unimplemented system call",
		hint: "The program used a Linux system call the Jerboa kernel does not implement — most often process\n" +
			"management (fork/exec/clone) or an exotic ioctl. Unikernels run exactly one process;\n" +
			"check whether the program can be configured not to spawn helpers or daemonize.\n" +
			"Programs that probe for an optional call and fall back print this line too, so it\n" +
			"only matters if the program stopped right after it.",
		onlyIfFailed: true,
	},
	{
		pattern: "could not locate my own executable",
		hint: "The program looks up its own path (/proc/self/exe) to find its install prefix, but it\n" +
			"was placed at a different path than it expects. Set [program] path in unikernel.toml\n" +
			"to the FULL in-image path (e.g. /usr/local/bin/postgres), not a bare name that\n" +
			"may match a same-named launcher stub at the image root.",
	},
	{
		pattern: "error loading shared library",
		hint: "A shared library the program needs is missing from the image. Build on top of a base\n" +
			"image that ships it (from = \"...\" in unikernel.toml), include it with [[copy]], or\n" +
			"use a statically linked binary. 'jerboa build' preflight reports these before booting.",
	},
	{
		pattern: "cannot open shared object file",
		hint: "A shared library the program needs is missing from the image. Build on top of a base\n" +
			"image that ships it (from = \"...\" in unikernel.toml), include it with [[copy]], or\n" +
			"use a statically linked binary.",
	},
	{
		pattern: "pre-existing shared memory block",
		hint: "PostgreSQL found a stale postmaster.pid from an ungraceful shutdown (the previous VM\n" +
			"was killed instead of stopped). Always stop database VMs with 'jerboa stop' so they\n" +
			"checkpoint and clear their lock; re-seed the volume to clear a stale lock.",
	},
	{
		pattern: "out of memory",
		hint: "The guest ran out of RAM. Raise the VM memory with 'jerboa run --memory 512M' or bake\n" +
			"a bigger default into the image ([run] memory in unikernel.toml).",
	},
	{
		pattern: "failed to allocate",
		hint: "The guest is likely short on RAM. Raise the VM memory with 'jerboa run --memory 512M'\n" +
			"or bake a bigger default into the image ([run] memory in unikernel.toml).",
	},
	{
		pattern: "no space left on device",
		hint: "The root image filesystem is full. Reserve free space for runtime writes with\n" +
			"disk_size in unikernel.toml (e.g. disk_size = \"1G\") — the image is sized to its\n" +
			"contents by default, leaving no room for logs, temp files, or database writes.",
	},
	{
		pattern: "read-only file system",
		hint: "The program wrote to a path that does not exist in the image. Declare writable\n" +
			"directories with [build] dirs in unikernel.toml, or mount a volume there (-v).",
	},
}

// scanGuestHints returns the hints whose pattern appears in logs, in table
// order, at most once each. ended reports whether the program has stopped;
// signatures that healthy programs also print (onlyIfFailed) are left out
// unless it stopped with an error (programFailed).
func scanGuestHints(logs string, ended bool) []guestHint {
	failed := ended && programFailed(logs)
	lower := strings.ToLower(logs)
	var matched []guestHint
	for _, h := range guestHintTable {
		if h.onlyIfFailed && !failed {
			continue
		}
		if strings.Contains(lower, strings.ToLower(h.pattern)) {
			matched = append(matched, h)
		}
	}
	return matched
}

// kernelExitPrefix starts the line the Jerboa kernel prints with the
// program's exit status when it ends ("jk: exit 0").
const kernelExitPrefix = "jk: exit "

// vmmErrorMarker starts the line the daemon adds to a VM's console when the
// guest ended with an error (a non-zero status, a fault, a dead VMM).
var vmmErrorMarker = "[" + hypervisor.Name + " error]"

// programFailed reports whether the console output of a program that has
// stopped says it stopped with an error: the last status the kernel printed
// is not 0, or the daemon recorded an error. With neither (an older kernel,
// output cut short) it counts as failed, so a hint is shown rather than lost.
//
// A program that ended because someone stopped the VM did not fail: the
// daemon ends that console with the stop notice, and the status is then 0,
// 143 (the stop's SIGTERM, not handled) or 137 (stop --force), or there is
// none when the VMM was killed before the kernel printed it.
func programFailed(logs string) bool {
	if i := strings.LastIndex(logs, hypervisor.StopNotice); i >= 0 && strings.TrimSpace(logs[i+len(hypervisor.StopNotice):]) == "" {
		code, ok := lastExitStatus(logs[:i])
		return ok && code != 0 && code != 128+guestSIGTERM && code != 128+guestSIGKILL
	}
	if strings.Contains(logs, vmmErrorMarker) {
		return true
	}
	if code, ok := lastExitStatus(logs); ok {
		return code != 0
	}
	return true
}

// Linux signal numbers, which the guest's exit statuses use whatever the
// host is.
const (
	guestSIGKILL = 9
	guestSIGTERM = 15
)

// lastExitStatus returns the last status the kernel printed in logs.
func lastExitStatus(logs string) (int, bool) {
	i := strings.LastIndex(logs, kernelExitPrefix)
	if i < 0 {
		return 0, false
	}
	rest := logs[i+len(kernelExitPrefix):]
	if j := strings.IndexAny(rest, "\r\n"); j >= 0 {
		rest = rest[:j]
	}
	code, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil {
		return 0, false
	}
	return code, true
}

// printGuestHints scans logs for known failure signatures and prints an
// explanation block for each match. No output when nothing matches. ended is
// as for scanGuestHints.
func printGuestHints(w io.Writer, logs string, ended bool) {
	for _, h := range scanGuestHints(logs, ended) {
		fmt.Fprintf(w, "\nhint: matched %q\n", h.pattern)
		for _, line := range strings.Split(h.hint, "\n") {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
}

// hintCollector is an io.Writer that tees the stream to an inner writer while
// retaining a bounded copy for hint scanning once the stream ends. It keeps the
// tail of the stream — failure signatures appear near the end of a boot/run
// log, after the startup chatter — capped so a chatty guest cannot grow memory
// unboundedly; the daemon's own log ring buffer is similarly bounded.
type hintCollector struct {
	inner io.Writer
	buf   []byte
}

const hintCollectorMax = 256 << 10 // 256 KiB of retained serial output

func newHintCollector(inner io.Writer) *hintCollector {
	return &hintCollector{inner: inner}
}

func (h *hintCollector) Write(p []byte) (int, error) {
	h.buf = append(h.buf, p...)
	if len(h.buf) > hintCollectorMax {
		// Slide the window: keep only the most recent hintCollectorMax bytes.
		n := copy(h.buf, h.buf[len(h.buf)-hintCollectorMax:])
		h.buf = h.buf[:n]
	}
	return h.inner.Write(p) //nolint:wrapcheck // io.Writer pass-through: callers need the inner writer's error as-is
}

// PrintHints scans the retained output and prints matched hints to w. The
// stream it collected ends when the VM stops, so the program has ended.
func (h *hintCollector) PrintHints(w io.Writer) {
	printGuestHints(w, string(h.buf), true)
}

// PrintHintsAfter is PrintHints for a stream that ended with streamErr. A
// stream cut short (Ctrl-C, a dropped connection) does not mean the program
// stopped: it counts as ended only if its output says so, with the kernel's
// exit line or the daemon's error marker.
func (h *hintCollector) PrintHintsAfter(w io.Writer, streamErr error) {
	logs := string(h.buf)
	ended := streamErr == nil || strings.Contains(logs, kernelExitPrefix) || strings.Contains(logs, vmmErrorMarker)
	printGuestHints(w, logs, ended)
}
