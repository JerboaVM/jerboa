package vm

import (
	"fmt"
	"strconv"
	"strings"
)

// GuestSignal is a signal as the guest numbers it. The guest program sees
// Linux numbers on every host: SIGUSR1 is 10 in the guest even when the
// daemon runs on macOS, where the host's SIGUSR1 is 30.
type GuestSignal int

// The signals with a meaning of their own to the daemon. Every other one is
// passed to the guest program.
const (
	SigHUP  GuestSignal = 1
	SigINT  GuestSignal = 2
	SigQUIT GuestSignal = 3
	SigKILL GuestSignal = 9
	SigUSR1 GuestSignal = 10
	SigUSR2 GuestSignal = 12
	SigTERM GuestSignal = 15
)

// maxGuestSignal is the highest signal the VMM passes on (Linux's SIGRTMAX).
const maxGuestSignal = 64

// guestSignalNames are the Linux names of the standard signals.
var guestSignalNames = map[string]GuestSignal{
	"HUP": 1, "INT": 2, "QUIT": 3, "ILL": 4, "TRAP": 5, "ABRT": 6, "BUS": 7,
	"FPE": 8, "KILL": 9, "USR1": 10, "SEGV": 11, "USR2": 12, "PIPE": 13,
	"ALRM": 14, "TERM": 15, "STKFLT": 16, "CHLD": 17, "CONT": 18, "STOP": 19,
	"TSTP": 20, "TTIN": 21, "TTOU": 22, "URG": 23, "XCPU": 24, "XFSZ": 25,
	"VTALRM": 26, "PROF": 27, "WINCH": 28, "IO": 29, "PWR": 30, "SYS": 31,
}

// ParseGuestSignal reads a signal given by name ("SIGHUP", "HUP", any case)
// or by its Linux number ("1"), and refuses anything that is not a signal
// the guest can receive.
func ParseGuestSignal(s string) (GuestSignal, error) {
	name := strings.ToUpper(strings.TrimSpace(s))
	if sig, ok := guestSignalNames[strings.TrimPrefix(name, "SIG")]; ok {
		return sig, nil
	}
	n, err := strconv.Atoi(name)
	if err != nil {
		return 0, fmt.Errorf("unknown signal %q: give a name such as SIGHUP or a Linux signal number 1-%d", s, maxGuestSignal)
	}
	if n < 1 || n > maxGuestSignal {
		return 0, fmt.Errorf("signal %d is out of range: Linux signal numbers are 1-%d", n, maxGuestSignal)
	}
	return GuestSignal(n), nil
}

// String names the signal the way Linux does, or by number.
func (s GuestSignal) String() string {
	for name, n := range guestSignalNames {
		if n == s {
			return "SIG" + name
		}
	}
	return strconv.Itoa(int(s))
}
