//go:build linux || (darwin && arm64)

package vm

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sparkLock tries to lock VM id's console file exclusively, as Spark does
// before it rewrites the file to bound it, through a handle of its own.
func sparkLock(t *testing.T, id string) (*os.File, error) {
	t.Helper()
	f, err := os.OpenFile(consolePath(id), os.O_RDWR, 0)
	require.NoError(t, err)
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a file descriptor fits in an int
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// sparkRewrite rewrites VM id's console file the way Spark bounds it.
func sparkRewrite(t *testing.T, f *os.File, dropped, tail string) {
	t.Helper()
	require.NoError(t, f.Truncate(0))
	_, err := f.WriteAt([]byte("spark: console: dropped the oldest "+dropped+" bytes\n"+tail), 0)
	require.NoError(t, err)
}

// While the daemon follows a console file, Spark cannot lock it, so it never
// rewrites it under the reader; once the daemon lets it go, Spark can. The
// VMM's handle can be read, which Spark needs to keep the file's tail.
func TestConsoleReaderLocksOutSparksRewrite(t *testing.T) {
	const id = "locktest0001"
	c, err := openConsole(id)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(c.path) })

	_, err = sparkLock(t, id)
	require.ErrorIs(t, err, syscall.EWOULDBLOCK, "Spark must not bound a console file the daemon reads")

	_, err = c.w.WriteString("guest output\n")
	require.NoError(t, err)
	buf := make([]byte, 5)
	_, err = c.w.ReadAt(buf, 0)
	require.NoError(t, err, "Spark reads the tail it keeps through its own handle")
	assert.Equal(t, "guest", string(buf))

	require.NoError(t, c.r.Close())
	f, err := sparkLock(t, id)
	require.NoError(t, err, "once the daemon lets the file go, Spark bounds it")
	_ = f.Close()
	_ = c.w.Close()
}

// A daemon that takes a VM over while Spark rewrites its console waits for
// the rewrite, then reads the file as Spark left it: the line saying what was
// dropped, then the kept tail. Neither the old content nor a mix of both.
func TestAdoptedConsoleWaitsForSparksRewrite(t *testing.T) {
	const id = "locktest0002"
	t.Cleanup(func() { _ = os.Remove(consolePath(id)) })
	appendConsole(t, id, strings.Repeat("old line\n", 1000))
	spark, err := sparkLock(t, id)
	require.NoError(t, err)

	type opened struct {
		f      *os.File
		offset int64
	}
	got := make(chan opened, 1)
	go func() {
		f, offset, ok := openConsoleTail(id)
		if !ok {
			got <- opened{}
			return
		}
		got <- opened{f, offset}
	}()
	select {
	case <-got:
		t.Fatal("the console was opened while Spark rewrote it")
	case <-time.After(200 * time.Millisecond):
	}
	sparkRewrite(t, spark, "8000", "kept line\n")
	require.NoError(t, spark.Close())

	var o opened
	select {
	case o = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the console was never opened after Spark let it go")
	}
	require.NotNil(t, o.f)
	defer o.f.Close() //nolint:errcheck // a test's read handle
	assert.Zero(t, o.offset)
	data, err := io.ReadAll(o.f)
	require.NoError(t, err)
	assert.Equal(t, "spark: console: dropped the oldest 8000 bytes\nkept line\n", string(data))
}

// A lock Spark keeps does not hold the daemon up for good: after
// consoleLockWait it reads the file without it.
func TestAdoptedConsoleDoesNotWaitForever(t *testing.T) {
	const id = "locktest0003"
	restore := consoleLockWait
	consoleLockWait = 50 * time.Millisecond
	t.Cleanup(func() { consoleLockWait = restore; _ = os.Remove(consolePath(id)) })
	appendConsole(t, id, "printed\n")
	spark, err := sparkLock(t, id)
	require.NoError(t, err)
	defer spark.Close() //nolint:errcheck // the stand-in for Spark

	f, offset, ok := openConsoleTail(id)
	require.True(t, ok)
	defer f.Close() //nolint:errcheck // a test's read handle
	assert.Zero(t, offset)
}

// A console file rewritten under a reader that holds no lock (one Spark
// rewrote before the daemon took it over) is read again from its start: the
// tail Spark kept is shown, and nothing read before is shown twice.
func TestConsoleTailFollowsARewrittenFile(t *testing.T) {
	const id = "locktest0004"
	t.Cleanup(func() { _ = os.Remove(consolePath(id)) })
	appendConsole(t, id, "")
	r, err := os.Open(consolePath(id))
	require.NoError(t, err)
	out := &syncBuf{}
	tail := newConsoleTail(id, r, consolePath(id), 0, out)
	go tail.run()

	old := strings.Repeat("old line\n", 500)
	appendConsole(t, id, old)
	require.Eventually(t, func() bool { return out.String() == old }, 10*time.Second, time.Millisecond)

	w, err := os.OpenFile(consolePath(id), os.O_RDWR, 0)
	require.NoError(t, err)
	sparkRewrite(t, w, "4000", "kept line\n")
	require.NoError(t, w.Close())
	appendConsole(t, id, "new line\n")

	want := old + "spark: console: dropped the oldest 4000 bytes\nkept line\nnew line\n"
	require.Eventually(t, func() bool { return out.String() == want }, 10*time.Second, time.Millisecond,
		"output after the rewrite: %q", strings.TrimPrefix(out.String(), old))
	tail.finish()
}
