//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Spark's last_error reaches the user as a sentence, not as JSON; a published
// port its user-mode network could not take says so as the Jerboa network
// does.
func TestDescribeVMMFault(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"fault_code":"BOOT_FAILED","fault_message":"network: the user-mode network did not start: TCP forward 127.0.0.1:18117: Address already in use (os error 48)"}`,
			"host port 127.0.0.1:18117/tcp is already in use by another VM or program: publish the VM on another port (-p)"},
		{`{"fault_code":"BOOT_FAILED","fault_message":"network: UDP forward 0.0.0.0:53: address already in use (os error 98)"}`,
			"host port 0.0.0.0:53/udp is already in use by another VM or program: publish the VM on another port (-p)"},
		{`{"fault_code":"BOOT_FAILED","fault_message":"kernel image is not an ELF"}`, "kernel image is not an ELF"},
		{`{"fault_code":"RSS_LIMIT_EXCEEDED"}`, "RSS_LIMIT_EXCEEDED"},
		{`null`, "no reason given"},
		{``, "no reason given"},
		{`"plain text"`, `"plain text"`},
	} {
		require.Equal(t, tc.want, describeVMMFault(json.RawMessage(tc.raw)), tc.raw)
	}
}

// A guest that did not exit cleanly is described by its program's exit code
// or the VM's failure, not by the VMM's state names and a JSON null.
func TestGuestExitError(t *testing.T) {
	for _, tc := range []struct {
		state string
		code  int
		raw   string
		want  string
	}{
		{"Exited", 7, `null`, "the program exited with code 7"},
		{"Exited", 1, `{"fault_code":"GUEST_PANIC","fault_message":"kernel panic"}`, "the program exited with code 1: kernel panic"},
		{"Failed", -1, `{"fault_code":"RSS_LIMIT_EXCEEDED"}`, "the VM failed: RSS_LIMIT_EXCEEDED"},
		{"Failed", 2, `null`, "the VM failed (exit code 2): no reason given"},
	} {
		err := guestExitError(tc.state, tc.code, json.RawMessage(tc.raw))
		require.EqualError(t, err, tc.want)
		require.NotContains(t, err.Error(), "null")
	}
}
