//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateSecurityPolicy(t *testing.T) {
	require.NoError(t, ValidateSecurityPolicy([]byte(`{"version": 1}`)))
	require.NoError(t, ValidateSecurityPolicy([]byte(`{"version": 1, "mode": "hardened", "public_egress": true,
		"egress": [{"protocol": "udp", "address": "127.0.0.1", "port": 53}], "dns": {"address": "1.1.1.1", "port": 53}}`)))
	for content, want := range map[string]string{
		`{"version": 1} {"version": 1}`: "more than one JSON value",
		`{"version": 1, "egres": []}`:   `unknown field "egres"`,
		`{"version": 0}`:                "version 0 is not supported",
		`{"version": 1, "egress": [{"protocol": "tcp", "address": "0.0.0.0", "port": 80}]}`:      "egress[0]",
		`{"version": 1, "egress": [{"protocol": "tcp", "address": "203.0.113.1", "port": 0}]}`:   "egress[0]",
		`{"version": 1, "dns": {"address": "1.1.1.1", "port": 0}}`:                               "dns must name",
		`{"version": 1, "listeners": [{"protocol": "tcp", "address": "127.0.0.1", "port": 80}]}`: "listeners are not accepted",
		tooManyEgress(maxPolicyEgress + 1):                                                       "65 egress rules, at most 64",
	} {
		require.ErrorContains(t, ValidateSecurityPolicy([]byte(content)), want, content)
	}
	require.NoError(t, ValidateSecurityPolicy([]byte(tooManyEgress(maxPolicyEgress))))
	// listeners is refused whatever it holds, but null is no listeners.
	require.ErrorContains(t, ValidateSecurityPolicy([]byte(`{"version": 1, "listeners": []}`)), "listeners are not accepted")
	require.NoError(t, ValidateSecurityPolicy([]byte(`{"version": 1, "listeners": null}`)))
}

// Startup accepts exactly what the first VM on a network accepts.
func TestValidateSecurityPolicyAgreesWithSharedNetworking(t *testing.T) {
	for _, content := range []string{
		`{"version": 1}`,
		`{"version": 1, "mode": "open"}`,
		`{"version": 1, "listeners": [{"protocol": "tcp", "address": "127.0.0.1", "port": 80}]}`,
		tooManyEgress(maxPolicyEgress),
		tooManyEgress(maxPolicyEgress + 1),
		`{"version": 1, "egress": [{"protocol": "tcp", "address": "0.0.0.0", "port": 80}]}`,
		`{"version": 1, "dns": {"address": "1.1.1.1", "port": 53}}`,
	} {
		m := &FirecrackerManager{fcSecurity: []byte(content)}
		_, sharedErr := m.sharedPolicy()
		require.Equal(t, sharedErr == nil, ValidateSecurityPolicy([]byte(content)) == nil, content)
	}
}

func tooManyEgress(n int) string {
	rules := make([]string, n)
	for i := range rules {
		rules[i] = fmt.Sprintf(`{"protocol": "tcp", "address": "203.0.113.1", "port": %d}`, i+1)
	}
	return `{"version": 1, "egress": [` + strings.Join(rules, ",") + `]}`
}
