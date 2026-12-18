package main

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// sanitizeTerminal removes terminal control sequences from guest output so a
// guest cannot drive the user's terminal (move the cursor, rewrite earlier
// lines, set the window title, write to the clipboard). Escape sequences are
// dropped whole; other control characters except tab and newline are
// dropped.
func sanitizeTerminal(s string) string {
	if !needsSanitizing(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			i = skipEscape(s, i+1)
			continue
		case c == '\n' || c == '\t':
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
		case c < utf8.RuneSelf:
			b.WriteByte(c)
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			// C1 controls (U+0080-U+009F) act like ESC sequences on some
			// terminals; invalid bytes are dropped too.
			if r != utf8.RuneError && (r < 0x80 || r > 0x9f) {
				b.WriteString(s[i : i+size])
			}
			i += size
			continue
		}
		i++
	}
	return b.String()
}

func needsSanitizing(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f || c >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// skipEscape returns the index after the escape sequence whose ESC precedes
// s[i].
func skipEscape(s string, i int) int {
	end, _ := escapeEnd(s, i)
	return end
}

// escapeEnd returns the index after the escape sequence whose ESC precedes
// s[i], and whether the sequence is complete in s: false when s ends before
// the sequence does, and the rest of it may come in later output.
func escapeEnd(s string, i int) (int, bool) {
	if i >= len(s) {
		return i, false
	}
	switch s[i] {
	case '[': // CSI: parameters and intermediates, then a final byte.
		for i++; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1, true
			}
		}
		return i, false
	case ']', 'P', '_', '^', 'X': // OSC, DCS, APC, PM, SOS: until BEL or ST.
		for i++; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1, true
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2, true
			}
		}
		return i, false
	default: // Two-byte sequence.
		return i + 1, true
	}
}

// incompleteTail returns where the escape sequence or UTF-8 character that
// s ends in the middle of starts, or len(s) when s ends on a boundary.
func incompleteTail(s string) int {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			end, complete := escapeEnd(s, i+1)
			if !complete {
				return i
			}
			i = end
		case c >= utf8.RuneSelf:
			if !utf8.FullRuneInString(s[i:]) {
				return i
			}
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
		default:
			i++
		}
	}
	return len(s)
}

// sanitizingWriter applies sanitizeTerminal to everything written to w. Guest
// output arrives in chunks that may split an escape sequence or a UTF-8
// character: the incomplete end of a chunk is held back and sanitized with
// the next one, so a color sequence cut in two is not printed as "[0m".
type sanitizingWriter struct {
	w       io.Writer
	pending []byte
}

// maxPendingEscape bounds what is held back: an escape sequence the guest
// never ends is dropped, as sanitizeTerminal drops one that ends the output,
// rather than kept growing.
const maxPendingEscape = 4 << 10

func (s *sanitizingWriter) Write(p []byte) (int, error) {
	data := string(s.pending) + string(p)
	cut := incompleteTail(data)
	if len(data)-cut > maxPendingEscape {
		cut = len(data)
	}
	s.pending = append(s.pending[:0], data[cut:]...)
	if _, err := io.WriteString(s.w, sanitizeTerminal(data[:cut])); err != nil {
		return 0, fmt.Errorf("write guest output: %w", err)
	}
	return len(p), nil
}

// guestOutput returns w, sanitized unless raw is set.
func guestOutput(w io.Writer, raw bool) io.Writer {
	if raw {
		return w
	}
	return &sanitizingWriter{w: w}
}

// termField makes a string the CLI did not author (a registry answer, a
// package index or manifest field, a compose file or stored VM name) safe to
// print inside one line of terminal output: control sequences are removed as
// for guest output, and newlines and tabs become spaces so the string cannot
// break a table row or forge another line.
func termField(s string) string {
	s = sanitizeTerminal(s)
	if !strings.ContainsAny(s, "\n\t") {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, s)
}
