package main

import (
	"os"
	"testing"
)

// The tests serve from the test binary itself: on a host that delegated a
// cgroup to it, the real hook would move the test process into a leaf.
func TestMain(m *testing.M) {
	enterDaemonCgroup = func() {}
	os.Exit(m.Run())
}
