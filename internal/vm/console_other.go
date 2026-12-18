//go:build (darwin && arm64) || (windows && amd64)

package vm

import "os"

// awaitConsoleReleased has nothing to wait for here: Spark's VMM is the
// supervisor's direct child, which the supervisor waits for.
func awaitConsoleReleased(*os.File) {}
