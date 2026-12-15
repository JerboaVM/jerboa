package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/api"
)

// hostile carries what a stored name or a daemon answer may hold: a CSI that
// erases the line, an OSC that sets the title, a C1 control, and a newline
// and carriage return that would start a forged line.
const hostile = "evil\x1b[2K\x1b]0;title\x07\u009b\r\nforged\tcol"

func requireCleanOutput(t *testing.T, out string) {
	t.Helper()
	for _, bad := range []string{"\x1b", "\r", "\x07", "\u009b"} {
		if strings.Contains(out, bad) {
			t.Fatalf("output keeps control sequence %q:\n%q", bad, out)
		}
	}
	if !strings.Contains(out, "evil") || !strings.Contains(out, "forged") {
		t.Fatalf("output lost the printable text:\n%q", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "forged") {
			t.Fatalf("a field started a line of its own:\n%q", out)
		}
	}
}

func TestDNSRecordsPrintCleanFields(t *testing.T) {
	var b bytes.Buffer
	err := printDNSRecords(&b, []api.DNSRecord{{Name: hostile, Network: hostile, IP: "10.0.0.2" + hostile, VMID: hostile}})
	if err != nil {
		t.Fatal(err)
	}
	requireCleanOutput(t, b.String())
	if lines := strings.Count(b.String(), "\n"); lines != 2 {
		t.Fatalf("want a header and one row, got %d lines:\n%s", lines, b.String())
	}
}

func TestDoctorReportPrintsCleanFindings(t *testing.T) {
	var b bytes.Buffer
	renderDoctor(&b, []api.SystemFinding{
		{Check: hostile, Severity: api.SeverityError, Message: hostile, Hint: hostile},
		{Check: "vms", Severity: hostile, Message: "ok"},
	})
	requireCleanOutput(t, b.String())
	// The column is as wide as the clean check name.
	clean := termField(hostile)
	if !strings.HasPrefix(b.String(), "[FAIL] "+clean+"  "+clean+"\n") {
		t.Fatalf("check column misaligned:\n%q", b.String())
	}
	if !strings.Contains(b.String(), "\n["+clean+"] vms"+strings.Repeat(" ", len(clean)-len("vms"))+"  ok\n") {
		t.Fatalf("unknown severity not printed clean:\n%q", b.String())
	}
}

func TestSystemDFAndPrunePrintCleanFields(t *testing.T) {
	var b bytes.Buffer
	if err := renderDF(&b, api.SystemDF{Usage: []api.SystemUsage{{Kind: hostile, Count: 1, Bytes: 10}}, Total: 100, Free: 50, DataDir: hostile}); err != nil {
		t.Fatal(err)
	}
	requireCleanOutput(t, b.String())

	b.Reset()
	renderPrune(&b, api.SystemPruneResult{
		DryRun:  true,
		Removed: []api.SystemPruneItem{{Kind: "vm", Name: hostile, Bytes: 1}, {Kind: hostile, Name: "x", Bytes: 1}},
		Errors:  []string{"vm " + hostile},
	})
	requireCleanOutput(t, b.String())
}

func TestDerivedDockerProgramPrintsClean(t *testing.T) {
	var b bytes.Buffer
	printDerivedProgram(&b, "/usr/bin/"+hostile, []string{hostile, "--flag"})
	requireCleanOutput(t, b.String())
	if !strings.Contains(b.String(), "--flag") {
		t.Fatalf("args lost:\n%q", b.String())
	}
}
