package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestScanGuestHintsMatchesKnownFailures(t *testing.T) {
	tests := []struct {
		logs        string
		wantPattern string
	}{
		{"initdb: popen failure: Cannot allocate memory", "popen failure"},
		{"postgres: could not locate my own executable path", "could not locate my own executable"},
		{"Error loading shared library libpq.so.5: No such file or directory", "error loading shared library"},
		{"FATAL: pre-existing shared memory block (key 5432001) is still in use", "pre-existing shared memory block"},
		{"write failed: No space left on device", "no space left on device"},
		// The kernel's own log line, as it prints it.
		{"[    0.412000] unimplemented system call 400 (args 0x0 0x0 0x0)", "unimplemented system call"},
	}
	for _, tt := range tests {
		hints := scanGuestHints(tt.logs, true)
		if len(hints) == 0 {
			t.Errorf("no hint matched for %q", tt.logs)
			continue
		}
		if hints[0].pattern != tt.wantPattern {
			t.Errorf("logs %q matched %q, want %q", tt.logs, hints[0].pattern, tt.wantPattern)
		}
	}
}

func TestScanGuestHintsPopenBeforeOOM(t *testing.T) {
	// "popen failure: Cannot allocate memory" must explain fork/exec, not OOM.
	hints := scanGuestHints("popen failure: Cannot allocate memory", true)
	if len(hints) == 0 || hints[0].pattern != "popen failure" {
		t.Fatalf("expected popen hint first, got %v", hints)
	}
}

func TestScanGuestHintsCleanLogs(t *testing.T) {
	if hints := scanGuestHints("database system is ready to accept connections", true); len(hints) != 0 {
		t.Fatalf("expected no hints for healthy logs, got %v", hints)
	}
}

// A healthy program that probes for an optional system call makes the kernel
// log "unimplemented system call" and carries on (mysql does at startup). While
// it runs, that line must not be presented as the cause of a failure.
func TestUnimplementedSyscallHintWaitsForTheProgramToEnd(t *testing.T) {
	logs := "[    0.412000] unimplemented system call 236 (args 0x0 0x0 0x0)\nready for connections"
	if hints := scanGuestHints(logs, false); len(hints) != 0 {
		t.Fatalf("running program: got hints %v, want none", hints)
	}
	var out bytes.Buffer
	printGuestHints(&out, logs, false)
	if out.Len() != 0 {
		t.Fatalf("running program: printed %q, want nothing", out.String())
	}
	if hints := scanGuestHints(logs, true); len(hints) != 1 || hints[0].pattern != "unimplemented system call" {
		t.Fatalf("ended program: got %v, want the syscall hint", hints)
	}
}

// A program that probed for a system call and later exited with status 0
// (mysql stopped cleanly) did not fail: the syscall line explains nothing.
// The hint is kept for a non-zero status, an error the daemon recorded, or
// output that says neither.
func TestUnimplementedSyscallHintOnlyForAFailedProgram(t *testing.T) {
	const probe = "[    0.412000] unimplemented system call 236 (args 0x0 0x0 0x0)\nready for connections\n"
	for _, tc := range []struct {
		name string
		logs string
		hint bool
	}{
		{"clean exit", probe + "shutdown complete\njk: exit 0\n", false},
		{"clean exit, CRLF", probe + "jk: exit 0\r\n", false},
		{"non-zero exit", probe + "jk: exit 1\n", true},
		{"killed", probe + "jk: exit 255\n", true},
		{"last status counts", probe + "jk: exit 0\nrestarting\njk: exit 3\n", true},
		{"daemon recorded an error", probe + "[spark error] guest exit: Failed, code -1, error fault\n", true},
		{"no status", probe, true},
		// jerboa stop of a program that does not handle SIGTERM: the status
		// is the stop's signal, not a failure (R1). The same after --force,
		// or when the VMM was killed before the kernel printed a status.
		{"stopped, SIGTERM not handled", probe + "jk: exit 143\n[jerboa] stopped on request\n", false},
		{"stopped with --force", probe + "jk: exit 137\n[jerboa] stopped on request\n", false},
		{"stopped, no status", probe + "[jerboa] stopped on request\n", false},
		{"stopped cleanly", probe + "jk: exit 0\n[jerboa] stopped on request\n", false},
		// A program that failed on its own while being stopped still did.
		{"stopped, own failure", probe + "jk: exit 3\n[jerboa] stopped on request\n", true},
		// 143 without the notice is a SIGTERM from somewhere else.
		{"SIGTERM, not a stop", probe + "jk: exit 143\n", true},
		// An earlier stop does not excuse a later failure.
		{"failure after a stop", probe + "jk: exit 143\n[jerboa] stopped on request\njk: exit 143\n", true},
	} {
		got := len(scanGuestHints(tc.logs, true)) == 1
		if got != tc.hint {
			t.Errorf("%s: hint shown = %v, want %v", tc.name, got, tc.hint)
		}
	}
}

// Signatures that only failing programs print are explained even while the VM
// is still up (e.g. a server whose worker could not load a library).
func TestFailureHintsDoNotWaitForTheProgramToEnd(t *testing.T) {
	if hints := scanGuestHints("Error loading shared library libpq.so.5", false); len(hints) != 1 {
		t.Fatalf("got %v, want the shared library hint", hints)
	}
}

func TestHintCollectorTeesAndScans(t *testing.T) {
	var inner bytes.Buffer
	c := newHintCollector(&inner)
	if _, err := c.Write([]byte("boot ok\nerror loading shared library libssl.so.3\n")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(inner.String(), "boot ok") {
		t.Fatal("collector did not tee to inner writer")
	}
	var hintOut bytes.Buffer
	c.PrintHints(&hintOut)
	if !strings.Contains(hintOut.String(), "shared library") {
		t.Fatalf("expected shared library hint, got %q", hintOut.String())
	}
}

func TestHintCollectorBounded(t *testing.T) {
	var inner bytes.Buffer
	c := newHintCollector(&inner)
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for i := 0; i < 10; i++ {
		if _, err := c.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.buf) > hintCollectorMax {
		t.Fatalf("retained %d bytes, cap is %d", len(c.buf), hintCollectorMax)
	}
	if inner.Len() != 10*64<<10 {
		t.Fatalf("inner writer received %d bytes, want all %d", inner.Len(), 10*64<<10)
	}
}

func TestHintCollectorRetainsTail(t *testing.T) {
	// Failure signatures appear at the END of a long log; the collector must
	// keep the most recent bytes, not the first ones.
	var inner bytes.Buffer
	c := newHintCollector(&inner)
	chunk := bytes.Repeat([]byte("startup chatter\n"), 4<<10) // 64 KiB per write
	for i := 0; i < 8; i++ {                                  // 512 KiB, twice the cap
		if _, err := c.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write([]byte("write failed: No space left on device\n")); err != nil {
		t.Fatal(err)
	}
	var hintOut bytes.Buffer
	c.PrintHints(&hintOut)
	if !strings.Contains(hintOut.String(), "no space left on device") {
		t.Fatalf("failure signature past the retention cap was lost: %q", hintOut.String())
	}
}

func TestTailLines(t *testing.T) {
	s := "a\nb\nc\nd\n"
	if got := tailLines(s, 2); got != "c\nd" {
		t.Fatalf("tailLines = %q", got)
	}
	if got := tailLines("only", 5); got != "only" {
		t.Fatalf("tailLines short input = %q", got)
	}
}

func TestIndentLines(t *testing.T) {
	if got := indentLines("a\nb"); got != "  a\n  b" {
		t.Fatalf("indentLines = %q", got)
	}
	if got := indentLines(""); got != "" {
		t.Fatalf("indentLines empty = %q", got)
	}
}

func TestPrintGuestHintsFormat(t *testing.T) {
	var out bytes.Buffer
	printGuestHints(&out, "error loading shared library libssl.so.3", true)
	s := out.String()
	if !strings.Contains(s, `hint: matched "error loading shared library"`) {
		t.Fatalf("missing hint header: %q", s)
	}
	if !strings.Contains(s, "statically linked") {
		t.Fatalf("missing hint body: %q", s)
	}
	out.Reset()
	printGuestHints(&out, "all good", true)
	if out.Len() != 0 {
		t.Fatalf("expected no output for clean logs, got %q", out.String())
	}
}
