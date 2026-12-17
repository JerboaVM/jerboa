//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/vm"
)

// Signals are numbered as the guest (Linux) numbers them on every host: on
// macOS the host's SIGUSR1 is 30, the guest's is 10.
func TestParseSig(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    vm.GuestSignal
		wantErr bool
	}{
		{"SIGTERM", "SIGTERM", vm.SigTERM, false},
		{"SIGINT", "SIGINT", vm.SigINT, false},
		{"SIGKILL", "SIGKILL", vm.SigKILL, false},
		{"SIGHUP", "SIGHUP", vm.SigHUP, false},
		{"SIGQUIT", "SIGQUIT", vm.SigQUIT, false},
		{"SIGUSR1", "SIGUSR1", vm.SigUSR1, false},
		{"SIGUSR2", "SIGUSR2", vm.SigUSR2, false},
		{"no prefix, lower case", "hup", vm.SigHUP, false},
		{"SIGWINCH", "SIGWINCH", 28, false},
		{"numeric 15", "15", vm.SigTERM, false},
		{"numeric 12 is SIGUSR2", "12", vm.SigUSR2, false},
		{"numeric 64", "64", 64, false},
		{"numeric 0", "0", 0, true},
		{"negative", "-5", 0, true},
		{"too large", "65", 0, true},
		{"way too large", "999", 0, true},
		{"trailing junk", "12abc", 0, true},
		{"unknown name", "SIGBADMAGIC", 0, true},
		{"empty string", "", 0, true},
		{"non-numeric string", "abc", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSig(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func FuzzParseSig(f *testing.F) {
	for _, s := range []string{"SIGHUP", "12", "0", "-5", "999", "sigusr1", " 9 "} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		sig, err := parseSig(s)
		if err == nil && (sig < 1 || sig > 64) {
			t.Fatalf("parseSig(%q) = %d, outside 1-64", s, sig)
		}
	})
}
