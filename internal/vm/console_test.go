//go:build linux || (darwin && arm64)

package vm

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncBuf is a bytes.Buffer safe for the tail's goroutine and the test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// appendConsole writes to VM id's console file as its VMM does.
func appendConsole(t *testing.T, id, text string) {
	t.Helper()
	f, err := os.OpenFile(consolePath(id), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(text)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// A VM a restarted daemon takes over keeps its console (F-m11): what the
// guest printed before, and while no daemon ran, is in the log, followed by
// the note of the restart and by what it prints afterwards. Once its VMM
// ends, the rest is read and the file goes.
func TestFaults_AdoptedVMKeepsItsConsole(t *testing.T) {
	store := NewMemoryStore()
	v, err := store.Create(Config{Name: "app", ImagePath: "a.img"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(consolePath(v.ID)) })
	appendConsole(t, v.ID, "printed before the restart\n")
	pid, _ := survivingHypervisor(t, v.ID)
	v.mu.Lock()
	v.State = StateRunning
	v.mu.Unlock()

	require.False(t, recoverVM(store, v, pid))
	logs := string(v.Logs())
	assert.NotContains(t, logs, "not available")
	before := strings.Index(logs, "printed before the restart")
	note := strings.Index(logs, "the daemon restarted at")
	require.True(t, before >= 0 && note > before, "log: %q", logs)

	appendConsole(t, v.ID, "printed after the restart\n")
	require.Eventually(t, func() bool { return strings.Contains(string(v.Logs()), "printed after the restart") },
		10*time.Second, 5*time.Millisecond, "the adopted VM's console is not followed")
	appendConsole(t, v.ID, "last words\n")
	killPID(pid)
	select {
	case <-v.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the adopted VM did not stop")
	}
	assert.Contains(t, string(v.Logs()), "last words")
	_, err = os.Stat(consolePath(v.ID))
	assert.True(t, os.IsNotExist(err), "the console file outlives the VM: %v", err)
}

// A VM whose VMM ended while no daemon ran shows what it printed last.
func TestFaults_DeadVMShowsItsLastConsole(t *testing.T) {
	store := NewMemoryStore()
	v, err := store.Create(Config{Name: "app", ImagePath: "a.img"})
	require.NoError(t, err)
	appendConsole(t, v.ID, "jk: exit 3\n")
	v.mu.Lock()
	v.State = StateRunning
	v.mu.Unlock()

	require.True(t, recoverVM(store, v, 0))
	assert.Equal(t, StateStopped, v.GetState())
	assert.Contains(t, string(v.Logs()), "jk: exit 3")
	_, err = os.Stat(consolePath(v.ID))
	assert.True(t, os.IsNotExist(err), "the console file outlives the VM: %v", err)
}

// The console file does not grow without bound: once read and past
// consoleFileMax it is emptied, and what the VMM appends next is followed
// from its start. Nothing written while the tail waits is lost.
func TestConsoleTailEmptiesAFullFile(t *testing.T) {
	restore := consoleFileMax
	consoleFileMax = 1024
	t.Cleanup(func() { consoleFileMax = restore })

	c, err := openConsole("tailtest0001")
	require.NoError(t, err)
	writer := c.w
	out := &syncBuf{}
	t.Cleanup(func() { _ = os.Remove(c.path) })
	tail := newConsoleTail("tailtest0001", c.r, c.path, 0, out)
	go tail.run()

	var want strings.Builder
	for i := range 8 {
		chunk := strings.Repeat(string(rune('a'+i)), 700) + "\n"
		want.WriteString(chunk)
		_, err := writer.WriteString(chunk)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return out.String() == want.String() }, 10*time.Second, time.Millisecond)
		require.Eventually(t, func() bool {
			fi, err := os.Stat(c.path)
			return err == nil && fi.Size() < consoleFileMax+701
		}, 10*time.Second, time.Millisecond, "the console file keeps growing")
	}
	_, err = writer.WriteString("tail end\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	tail.finish()
	assert.Equal(t, want.String()+"tail end\n", out.String())
	_, err = os.Stat(c.path)
	assert.True(t, os.IsNotExist(err))
}
