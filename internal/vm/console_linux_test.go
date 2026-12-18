//go:build linux

package vm

import (
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A VM is over only once every process that inherited its console has let
// go of it: Spark's relay and VMM outlive a killed supervisor for a moment,
// with the VM's disks open, and what they print last belongs to the console.
func TestConsoleFinishWaitsForProcessesThatHoldIt(t *testing.T) {
	c, err := openConsole("holdtest0001")
	require.NoError(t, err)
	out := &syncBuf{}
	// A process standing for a supervisor's child: it outlives the
	// supervisor (here: the console is finished at once) and writes last.
	child := exec.Command("sh", "-c", "sleep 0.5; echo last words")
	child.Stdout = c.w
	require.NoError(t, child.Start())
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	tail := newConsoleTail("holdtest0001", c.r, c.path, 0, out)
	_ = c.w.Close()
	go tail.run()

	begin := time.Now()
	tail.finish()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the child did not exit")
	}
	assert.GreaterOrEqual(t, time.Since(begin), 400*time.Millisecond, "finish did not wait for the process holding the console")
	assert.Contains(t, out.String(), "last words")
}

// A process that never lets go of the console does not hold the end of the
// VM for good: finish gives up after consoleReleaseWait.
func TestConsoleFinishGivesUpOnAProcessThatKeepsIt(t *testing.T) {
	restore := consoleReleaseWait
	consoleReleaseWait = 300 * time.Millisecond
	t.Cleanup(func() { consoleReleaseWait = restore })
	c, err := openConsole("holdtest0002")
	require.NoError(t, err)
	child := exec.Command("sleep", "30")
	child.Stdout = c.w
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	tail := newConsoleTail("holdtest0002", c.r, c.path, 0, &syncBuf{})
	_ = c.w.Close()
	go tail.run()

	begin := time.Now()
	tail.finish()
	elapsed := time.Since(begin)
	assert.GreaterOrEqual(t, elapsed, consoleReleaseWait)
	assert.Less(t, elapsed, 10*time.Second)
}
