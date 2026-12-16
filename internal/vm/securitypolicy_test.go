//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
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
		`{"version": 1, "egress": [{"protocol": "tcp", "address": "0.0.0.0", "port": 80}]}`:    "egress[0]",
		`{"version": 1, "egress": [{"protocol": "tcp", "address": "203.0.113.1", "port": 0}]}`: "egress[0]",
		`{"version": 1, "dns": {"address": "1.1.1.1", "port": 0}}`:                             "dns must name",
	} {
		require.ErrorContains(t, ValidateSecurityPolicy([]byte(content)), want, content)
	}
}
