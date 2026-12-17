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
