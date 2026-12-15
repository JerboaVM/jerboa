//go:build !linux && !darwin

package diskclone

import "os"

// cloneFile has no copy-on-write clone primitive on this platform.
func cloneFile(_, _ string) bool { return false }

// cloneOpenFile has no copy-on-write clone primitive on this platform.
func cloneOpenFile(string, *os.File) bool { return false }
