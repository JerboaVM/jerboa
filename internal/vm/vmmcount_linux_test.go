//go:build linux

package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIsVMMChild(t *testing.T) {
	for line, want := range map[string]bool{
		"/bin/spark\x00--vmm-child\x00--config-file\x00/tmp/c.json\x00": true,
		"/bin/spark\x00usernet\x00--config\x00/tmp/u.json\x00":          false,
		"/bin/spark\x00netrelay\x00--socket\x00/tmp/s\x00":              false,
		"/bin/spark\x00--api-sock\x00/tmp/fc-x.sock\x00":                false,
		"": false,
	} {
		require.Equal(t, want, isVMMChild([]byte(line)), "%q", line)
	}
}

// When a guest exits, Spark ends the network helper and only then flushes the
// guest's disks. The VMM is alive all that time: a flush longer than vmmGrace
// must not be taken for a lost VMM.
func TestVMMChildCount_HelperEndsBeforeTheVMM(t *testing.T) {
	dir := t.TempDir()
	helperPID := filepath.Join(dir, "helper.pid")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "usernet"), []byte("echo $$ > helper.pid.tmp\nmv helper.pid.tmp helper.pid\nread x\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vmm"), []byte("sh usernet <&3 &\nwait\nread x\n"), 0o600))
	// Everything ends when the test closes the pipe.
	cmd := exec.Command("sh", "-c", "exec 3<&0; sh vmm --vmm-child <&3 & wait")
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })

	var helper int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(helperPID)
		if err != nil {
			return false
		}
		helper, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)

	w := &vmmWatch{root: cmd.Process.Pid, count: vmmChildCount}
	now := time.Now()
	require.False(t, w.lost(now))
	require.Equal(t, 1, w.max, "only the VMM counts")

	require.NoError(t, syscall.Kill(helper, syscall.SIGKILL))
	require.Eventually(t, func() bool { return syscall.Kill(helper, 0) != nil }, 10*time.Second, 10*time.Millisecond)
	for elapsed := time.Duration(0); elapsed < 5*vmmGrace; elapsed += vmmCheckEvery {
		now = now.Add(vmmCheckEvery)
		require.False(t, w.lost(now), "the VMM is still flushing at %s", elapsed)
	}
}
