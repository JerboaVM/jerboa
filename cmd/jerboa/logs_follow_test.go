package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
				printed.WriteString(f.next(start, r.s))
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
	printed := f.next(old.dropped, old.s)
	// The new daemon's log: the end of the console file, the note, and what
	// the guest printed since.
	restarted := strings.Join(lines[2000:3000], "") + "[jerboa] the daemon restarted\n" + strings.Join(lines[3000:3010], "")
	printed += f.next(0, restarted)
	assert.Equal(t, 1, strings.Count(printed, "line 2999\n"), "logs -f printed again what it had printed")
	assert.True(t, strings.HasSuffix(printed, "line 2999\n[jerboa] the daemon restarted\n"+strings.Join(lines[3000:3010], "")))
}
