//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// parseMiB takes every size validateVMConfig accepts, and its errors speak
// of memory, not of the parser (v0.1.2 printed `parseMiB: strconv.Atoi:
// parsing "2T"`).
func TestParseMiB(t *testing.T) {
	for in, want := range map[string]int{
		"": 128, "512": 512, "256M": 256, "256m": 256, "256MB": 256, "256MiB": 256, "1G": 1024, "2Gi": 2048,
		"2GiB": 2048, "2gb": 2048, "1T": 1 << 20, "2048K": 2, "4096KiB": 4,
	} {
		got, err := parseMiB(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
		if in != "" {
			require.True(t, memoryRe.MatchString(in), in)
		}
	}
	for in, want := range map[string]string{
		"lots":     `memory "lots" is not a size like 256M or 1G`,
		"2X":       `memory "2X" is not a size like 256M or 1G`,
		"0":        `memory "0" is not a size like 256M or 1G`,
		"512K":     `memory "512K" is less than 1 MiB`,
		"9999999T": `memory "9999999T" is too large`,
	} {
		_, err := parseMiB(in)
		require.EqualError(t, err, want, in)
		require.NotContains(t, err.Error(), "parseMiB")
		require.NotContains(t, err.Error(), "strconv")
	}
}
