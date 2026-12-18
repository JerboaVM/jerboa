//go:build windows && amd64

package vm

import (
	"os"
	"time"
)

// shareConsole does nothing on Windows: Spark does not bound the console
// file there, whose handle is opened for appending only and cannot be
// truncated.
func shareConsole(*os.File, time.Duration) bool { return false }
