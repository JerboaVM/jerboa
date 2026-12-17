//go:build linux

package vm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsSparkWorker(t *testing.T) {
	for line, want := range map[string]bool{
		"/bin/spark\x00--vmm-child\x00--config-file\x00/tmp/c.json\x00": true,
		"/bin/spark\x00usernet\x00--config\x00/tmp/u.json\x00":          true,
		"/bin/spark\x00netrelay\x00--socket\x00/tmp/s\x00":              true,
		"/bin/spark\x00--api-sock\x00/tmp/fc-x.sock\x00":                false,
		"/bin/sh\x00-c\x00echo usernet\x00":                             false,
		"":                                                              false,
	} {
		require.Equal(t, want, isSparkWorker([]byte(line)), "%q", line)
	}
}
