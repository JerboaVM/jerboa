package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// ring keeps the last max bytes of what is written, dropping up to a line
// break as the daemon's log buffer does, and counts what it dropped.
type ring struct {
	max     int
	s       string
	dropped int64
}

func (r *ring) write(p string) {
	r.s += p
	if drop := len(r.s) - r.max; drop > 0 {
		if r.s[drop-1] != '\n' {
			if i := strings.IndexByte(r.s[drop:len(r.s)-1], '\n'); i >= 0 {
				drop += i + 1
			}
		}
		r.s = r.s[drop:]
		r.dropped += int64(drop)
	}
}

// v0.1.4 rc1: logs -f told what is new by the length of the logs, which stops
// growing once the daemon's ring buffer is full, so a VM that had printed
// more than the buffer holds was followed showing nothing new; and the ring,
// now dropping up to a line break, shrinks as often as it grows. What it
// prints is exactly what the guest printed, once, in order.
func TestLogFollowerPrintsWhatIsNewOnceTheBufferIsFull(t *testing.T) {
	distinct := func(i int) string { return fmt.Sprintf("%s tick %07d\n", strings.Repeat("x", i%50), i) }
	same := func(int) string { return "same line again\n" }
	for name, tc := range map[string]struct {
		line      func(int) string
		withStart bool // the daemon says where its logs start (v0.1.5)
	}{
		"distinct lines":               {distinct, true},
		"identical lines":              {same, true},
		"distinct lines, older daemon": {distinct, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := &ring{max: 8192}
			var f logFollower
			var printed, written strings.Builder
			for poll := range 300 {
				for j := range 1 + poll%7 {
					l := tc.line(poll*10 + j)
					r.write(l)
					written.WriteString(l)
				}
				start := r.dropped
				if !tc.withStart {
					start = 0
				}
				printed.WriteString(f.next("", start, r.s))
			}
			require.Greater(t, r.dropped, int64(8192), "the test did not fill the buffer")
			assert.Equal(t, written.String(), printed.String(), "logs -f did not print exactly what the guest printed")
		})
	}
}

// A daemon that restarted and took the VM over begins its logs again from the
// console file: logs -f goes on after what it printed, without printing it
// again.
func TestLogFollowerGoesOnAcrossADaemonRestart(t *testing.T) {
	var f logFollower
	var lines []string
	for i := range 3100 {
		lines = append(lines, fmt.Sprintf("line %04d\n", i))
	}
	old := &ring{max: 16384}
	for _, l := range lines[:3000] {
		old.write(l)
	}
	printed := f.next("", old.dropped, old.s)
	// The new daemon's log: the end of the console file, the note, and what
	// the guest printed since.
	restarted := strings.Join(lines[2000:3000], "") + "[jerboa] the daemon restarted\n" + strings.Join(lines[3000:3010], "")
	printed += f.next("", 0, restarted)
	assert.Equal(t, 1, strings.Count(printed, "line 2999\n"), "logs -f printed again what it had printed")
	assert.True(t, strings.HasSuffix(printed, "line 2999\n[jerboa] the daemon restarted\n"+strings.Join(lines[3000:3010], "")))
}

// v0.1.5 rc1 (F-2): a daemon that takes the VM over goes on with the count of
// the one before (the same run), its log made anew from the console file:
// what the guest printed while no daemon ran, then the note of the restart.
// logs -f prints exactly what follows what it printed, lines that repeat
// included, and all of the new log when it starts past that (the guest
// printed more than the daemon keeps while none ran).
func TestLogFollowerGoesOnWithTheRunOfTheDaemonBefore(t *testing.T) {
	const note = "[jerboa] the daemon restarted\n"
	for name, tc := range map[string]struct {
		before, down int // identical lines printed before the restart, and while no daemon ran
		keep         int // what the new daemon reads of the console file
	}{
		"a few lines while down":     {before: 300, down: 5, keep: 1 << 20},
		"many lines while down":      {before: 300, down: 200, keep: 1 << 20},
		"more than the log keeps":    {before: 300, down: 3000, keep: 4096},
		"nothing printed while down": {before: 300, down: 0, keep: 1 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			line := "same line again\n"
			file := strings.Repeat(line, tc.before)
			old := &ring{max: 2048}
			old.write("[jerboa] a note of the first daemon\n")
			var f logFollower
			var printed strings.Builder
			for i := 0; i < tc.before; i++ {
				if i == tc.before-5 {
					// The note of an earlier restart: in the log, not in
					// the console file the next daemon reads back.
					old.write("[jerboa] an earlier restart\n")
				}
				old.write(line)
				if i%37 == 0 {
					printed.WriteString(f.next("run1", old.dropped, old.s))
				}
			}
			printed.WriteString(f.next("run1", old.dropped, old.s))
			oldEnd := old.dropped + int64(len(old.s))

			printedUpTo := len(file) // the end of the old log is this byte of the file
			file += strings.Repeat(line, tc.down)
			offset := max(0, len(file)-tc.keep)
			start := oldEnd - int64(printedUpTo-offset)
			fresh := f.next("run1", start, file[offset:]+note)
			printed.WriteString(fresh)

			if offset > printedUpTo {
				assert.Equal(t, file[offset:]+note, fresh, "the log starts past what was printed: all of it is new")
				return
			}
			want := "[jerboa] a note of the first daemon\n" + strings.Repeat(line, tc.before-5) +
				"[jerboa] an earlier restart\n" + strings.Repeat(line, 5+tc.down) + note
			assert.Equal(t, want, printed.String(), "logs -f did not print exactly what the guest printed")
		})
	}
}

// logsDaemon answers logs -f as one daemon would, until it goes away.
type logsDaemon struct {
	answers []api.LogsResponse // one per poll; the last is repeated
	state   string             // what Get says once the answers are out
	gone    bool               // then the connection fails as when it restarts
	missing bool               // the VM is not known
	polls   int
}

func (d *logsDaemon) Logs(context.Context, string) (api.LogsResponse, error) {
	if d.missing {
		return api.LogsResponse{}, &api.RPCError{Code: -32000, Message: "get VM x: not found"}
	}
	if d.polls >= len(d.answers) && d.gone {
		return api.LogsResponse{}, fmt.Errorf("logs: decode response: %w", io.EOF)
	}
	a := d.answers[min(d.polls, len(d.answers)-1)]
	d.polls++
	return a, nil
}

func (d *logsDaemon) Get(context.Context, string) (api.VMInfo, error) {
	if d.polls >= len(d.answers) && d.state != "" {
		return api.VMInfo{State: d.state}, nil
	}
	return api.VMInfo{State: "running"}, nil
}

func (d *logsDaemon) Close() error { return nil }

// dialer hands out the daemons in turn, failing in between as a socket with
// no daemon behind it does.
func dialer(fails int, daemons ...*logsDaemon) func() (logsClient, error) {
	n, failed := 0, 0
	return func() (logsClient, error) {
		if n > 0 && failed < fails {
			failed++
			return nil, errors.New("dial unix jerboad.sock: connect: connection refused")
		}
		if n >= len(daemons) {
			return nil, errors.New("dial unix jerboad.sock: connect: no such file or directory")
		}
		n++
		return daemons[n-1], nil
	}
}

func fastFollow(t *testing.T) {
	old := followPollInterval
	followPollInterval = time.Millisecond
	t.Cleanup(func() { followPollInterval = old })
}

// v0.1.5 rc1 (F-2): logs -f ended with "logs: decode response: EOF" (rc 1)
// as soon as the daemon restarted. It now waits for the daemon to answer
// again and goes on after what it printed.
func TestFollowLogsGoesOnAcrossADaemonRestart(t *testing.T) {
	fastFollow(t)
	first := &logsDaemon{gone: true, answers: []api.LogsResponse{
		{Run: "r", Logs: "a\n"},
		{Run: "r", Logs: "a\nb\n"},
	}}
	second := &logsDaemon{state: "stopped", answers: []api.LogsResponse{
		// Before it has taken the VM over.
		{},
		{Run: "r", Start: 2, Logs: "b\nc while down\n[jerboa] the daemon restarted\n"},
		{Run: "r", Start: 2, Logs: "b\nc while down\n[jerboa] the daemon restarted\nd\n"},
	}}
	var out strings.Builder
	err := followLogs(t.Context(), dialer(3, first, second), "x", &out, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "a\nb\nc while down\n[jerboa] the daemon restarted\nd\n", out.String())
}

// A VM the daemon no longer knows after it restarted, and a daemon that does
// not come back, end logs -f with an error that says so.
func TestFollowLogsEndsWhenTheDaemonOrTheVMIsGone(t *testing.T) {
	fastFollow(t)
	first := func() *logsDaemon {
		return &logsDaemon{gone: true, answers: []api.LogsResponse{{Run: "r", Logs: "a\n"}}}
	}

	var out strings.Builder
	err := followLogs(t.Context(), dialer(0, first(), &logsDaemon{missing: true}), "x", &out, time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after the daemon restarted")
	assert.Contains(t, err.Error(), "not found")
	assert.Equal(t, "a\n", out.String())

	err = followLogs(t.Context(), dialer(1<<30, first()), "x", io.Discard, 50*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not answer again within 50ms")
	assert.Contains(t, err.Error(), "connection refused")
}
