//go:build windows && amd64

package vm

// removeSparkWorkspaces does nothing on Windows yet: the checks that keep it
// to this user's own workspaces (owner and mode) are Unix ones.
func removeSparkWorkspaces(int) {}
