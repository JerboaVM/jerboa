//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"strings"
	"testing"
)

// v0.1.4 rc1: once a guest printed more than the log holds, the log began in
// the middle of a line, because the ring dropped its oldest bytes by count.
// It drops up to the end of the line it cuts, when that line ends close
// enough and something follows it.
func TestSafeBufferDropsWholeLines(t *testing.T) {
	long := strings.Repeat("z", logLineCutMax+10)
	for name, tc := range map[string]struct {
		max    int
		writes []string
		want   string
	}{
		"cut in retained":      {max: 16, writes: []string{"aaaa\nbbbb\ncccc\n", "dd\n"}, want: "bbbb\ncccc\ndd\n"},
		"cut at a line":        {max: 10, writes: []string{"aaaa\nbbbb\n", "cccc\n"}, want: "bbbb\ncccc\n"},
		"line ends in the new": {max: 8, writes: []string{"aaaaaa", "aa\nbb\n"}, want: "bb\n"},
		"chunk larger than max": {
			max: 8, writes: []string{"xxxxxxxxxx\nyyyyy\nzz\n"}, want: "zz\n",
		},
		"chunk larger at a line": {max: 5, writes: []string{"xxxx\nyyyy\n"}, want: "yyyy\n"},
		// A line break that ends the data would leave nothing: cut by bytes.
		"only the last byte": {max: 4, writes: []string{"aaaaaa", "aaa\n"}, want: "aaa\n"},
		"no line break":      {max: 4, writes: []string{"abcdef", "gh"}, want: "efgh"},
		// A line longer than logLineCutMax past the cut stays cut.
		"line too long": {max: len(long), writes: []string{"a" + long, "\nend\n"}, want: long[5:] + "\nend\n"},
	} {
		t.Run(name, func(t *testing.T) {
			b := &safeBuffer{max: tc.max}
			for _, w := range tc.writes {
				n, err := b.Write([]byte(w))
				if err != nil || n != len(w) {
					t.Fatalf("write %q: %d, %v", w, n, err)
				}
				if len(b.buf) > b.max || cap(b.buf) > b.max {
					t.Fatalf("len %d cap %d exceed max %d", len(b.buf), cap(b.buf), b.max)
				}
			}
			if got := string(b.Bytes()); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
