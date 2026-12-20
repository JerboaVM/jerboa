//go:build linux || (darwin && arm64)

package vm

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// daemonGone stops following v's console as a daemon that is killed does:
// the console file and its anchor stay for the next one.
func daemonGone(t *testing.T, v *VM) {
	t.Helper()
	v.mu.Lock()
	tail := v.console
	v.console = nil
	v.mu.Unlock()
	require.NotNil(t, tail)
	tail.once.Do(func() { close(tail.stop) })
	<-tail.done
	require.NoError(t, tail.f.Close())
}

// launchedConsole follows VM id's console as the daemon that launched its
// VMM does, and waits until it has copied text, which the guest printed.
func launchedConsole(t *testing.T, id, text string) *VM {
	t.Helper()
	c, err := openConsole(id)
	require.NoError(t, err)
	t.Cleanup(func() { removeVMRuntimeFiles(id) })
	v := &VM{ID: id}
	c.launched(v, &v.logBuf)
	appendConsole(t, id, text)
	require.Eventually(t, func() bool { return strings.HasSuffix(string(v.Logs()), text) },
		10*time.Second, 5*time.Millisecond)
	return v
}

// v0.1.5 rc1 (F-2): a daemon that took a running VM over counted its log
// from 0, so logs -f could only guess, from what it had printed, where to go
// on in it: with lines that repeat, it skipped what the guest printed while
// no daemon ran. The daemon that takes the VM over now goes on with the
// count of the one before: the place where that daemon's log ended is where
// its own log has the byte that followed in the file, past a note of the
// daemon's that is not in the file.
func TestFaults_AdoptedConsoleGoesOnWithTheCountOfTheDaemonBefore(t *testing.T) {
	store := NewMemoryStore()
	created, err := store.Create(Config{Name: "app", ImagePath: "a.img"})
	require.NoError(t, err)
	id := created.ID
	same := strings.Repeat("same line\n", 50)

	first := launchedConsole(t, id, same)
	// A note of the daemon's, which the file does not hold.
	_, _ = io.WriteString(&first.logBuf, "[jerboa] a note of the daemon\n")
	appendConsole(t, id, same)
	require.Eventually(t, func() bool { return first.logBuf.End() == int64(2*len(same)+len("[jerboa] a note of the daemon\n")) },
		10*time.Second, 5*time.Millisecond)
	daemonGone(t, first)
	run, start, logs := first.LogsTail()
	printedEnd := start + int64(len(logs))
	fi, err := os.Stat(consolePath(id))
	require.NoError(t, err)
	readUpTo := fi.Size()

	// While no daemon runs.
	appendConsole(t, id, strings.Repeat("same line\n", 7))

	second := &VM{ID: id}
	require.True(t, adoptConsole(second, "[jerboa] the daemon restarted\n"))
	t.Cleanup(func() { second.finishConsole() })
	run2, start2, logs2 := second.LogsTail()
	assert.Equal(t, run, run2, "the daemon that took the VM over counts its log anew")
	// Its log is the file from its start (it is short), then the note.
	require.True(t, strings.HasPrefix(string(logs2), same+same))
	assert.Equal(t, printedEnd, start2+readUpTo,
		"where the log of the daemon before ended is not where the next byte of the file is in the new log")
	at := printedEnd - start2
	assert.Equal(t, strings.Repeat("same line\n", 7)+"[jerboa] the daemon restarted\n", string(logs2[at:]))

	// And so on across the next restart, past the note of this one.
	appendConsole(t, id, "after\n")
	require.Eventually(t, func() bool { return strings.HasSuffix(string(second.Logs()), "after\n") },
		10*time.Second, 5*time.Millisecond)
	end2 := second.logBuf.End()
	daemonGone(t, second)
	appendConsole(t, id, "while down again\n")
	third := &VM{ID: id}
	require.True(t, adoptConsole(third, ""))
	t.Cleanup(func() { third.finishConsole() })
	run3, start3, logs3 := third.LogsTail()
	assert.Equal(t, run, run3)
	require.GreaterOrEqual(t, end2-start3, int64(0))
	assert.Equal(t, "while down again\n", string(logs3[end2-start3:]))
}

// A console file Spark rewrote while no daemon ran no longer has the offsets
// the anchor speaks of, and a console without one was launched by a daemon
// that kept none: the log counts in a run of its own, and a follower does
// not take its count for the previous one's.
func TestAdoptedConsoleCountsAnewWithoutAnAnchorThatHolds(t *testing.T) {
	store := NewMemoryStore()
	for name, change := range map[string]func(id string){
		"rewritten by Spark": func(id string) {
			require.NoError(t, os.WriteFile(consolePath(id), []byte(sparkDroppedLine+"64 bytes\nline\n"), 0o600))
		},
		"no anchor": func(id string) { removeConsoleAnchor(id) },
	} {
		t.Run(name, func(t *testing.T) {
			created, err := store.Create(Config{Name: "app-" + strings.ReplaceAll(name, " ", "-"), ImagePath: "a.img"})
			require.NoError(t, err)
			first := launchedConsole(t, created.ID, strings.Repeat("line\n", 20))
			daemonGone(t, first)
			run, _, _ := first.LogsTail()
			change(created.ID)

			second := &VM{ID: created.ID}
			require.True(t, adoptConsole(second, ""))
			t.Cleanup(func() { second.finishConsole() })
			run2, start2, _ := second.LogsTail()
			assert.NotEqual(t, run, run2)
			assert.NotEmpty(t, run2)
			assert.Zero(t, start2)
		})
	}
}
