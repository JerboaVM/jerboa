//go:build (darwin && arm64) || (windows && amd64)

package vm

// vmmChildCount is not needed here: Spark's VMM is the supervisor's direct
// child, whose end the supervisor reports itself.
func vmmChildCount(int) (int, bool) { return 0, false }
