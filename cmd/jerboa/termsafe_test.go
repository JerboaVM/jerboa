package main

import (
	"bytes"
	"testing"
)

func TestSanitizeTerminal(t *testing.T) {
	for in, want := range map[string]string{
		"plain line\n":                   "plain line\n",
		"tab\there\n":                    "tab\there\n",
		"\x1b[31mred\x1b[0m\n":           "red\n",
		"\x1b]0;title\x07after":          "after",
		"\x1b]52;c;ZXZpbA==\x1b\\after":  "after",
		"line\r\x1b[2Kfake\n":            "linefake\n",
		"bell\x07 back\x08 del\x7f":      "bell back del",
		"c1\u009b31m":                    "c131m",
		"héllo ✓\n":                      "héllo ✓\n",
		"bad\xffbyte":                    "badbyte",
		"\x1bc reset":                    " reset",
		"trailing\x1b":                   "trailing",
		"\x1bP1$r0m\x1b\\dcs":            "dcs",
		"unterminated \x1b]0;never ends": "unterminated ",
	} {
		if got := sanitizeTerminal(in); got != want {
			t.Errorf("sanitizeTerminal(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTermField(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                      "plain",
		"two\nlines\tand tab":        "two lines and tab",
		"\x1b[31mred\x1b[0m\r\n":     "red ",
		"name\x1b]0;title\x07\u009b": "name",
	} {
		if got := termField(in); got != want {
			t.Errorf("termField(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGuestOutputRaw(t *testing.T) {
	var b bytes.Buffer
	_, _ = guestOutput(&b, true).Write([]byte("\x1b[31m"))
	if b.String() != "\x1b[31m" {
		t.Fatalf("raw output changed: %q", b.String())
	}
	b.Reset()
	n, err := guestOutput(&b, false).Write([]byte("\x1b[31mx"))
	if err != nil || n != 6 || b.String() != "x" {
		t.Fatalf("sanitized write = %d, %v, %q", n, err, b.String())
	}
}

// Guest output arrives in chunks that may cut an escape sequence or a UTF-8
// character in two: the sanitized output is the same as for the whole
// stream, whatever the cut (no stray "[0m" after a split color reset).
func TestGuestOutputSplitAcrossWrites(t *testing.T) {
	const stream = "\x1b[31mred\x1b[0m ok \x1b]0;title\x07é\x1bcdone\n"
	want := sanitizeTerminal(stream)
	for cut := 1; cut < len(stream); cut++ {
		var b bytes.Buffer
		w := guestOutput(&b, false)
		for _, part := range []string{stream[:cut], stream[cut:]} {
			n, err := w.Write([]byte(part))
			if err != nil || n != len(part) {
				t.Fatalf("cut %d: write = %d, %v", cut, n, err)
			}
		}
		if b.String() != want {
			t.Errorf("cut %d: got %q, want %q", cut, b.String(), want)
		}
	}
	// Byte by byte too.
	var b bytes.Buffer
	w := guestOutput(&b, false)
	for i := 0; i < len(stream); i++ {
		_, _ = w.Write([]byte{stream[i]})
	}
	if b.String() != want {
		t.Errorf("byte by byte: got %q, want %q", b.String(), want)
	}
}

// An escape sequence the guest never ends is not held back without bound.
func TestGuestOutputUnendedEscapeIsBounded(t *testing.T) {
	var b bytes.Buffer
	w := guestOutput(&b, false).(*sanitizingWriter)
	_, _ = w.Write([]byte("\x1b]0;"))
	chunk := bytes.Repeat([]byte("a"), 1024)
	for range 8 {
		_, _ = w.Write(chunk)
	}
	if len(w.pending) > maxPendingEscape {
		t.Fatalf("held back %d bytes", len(w.pending))
	}
}
