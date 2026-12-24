//go:build windows

package childproc

import (
	"context"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestHideWindowSetsCreateNoWindow(t *testing.T) {
	HideWindow(nil)

	cmd := Command(context.Background(), "spark.exe", "--version")
	require.NotNil(t, cmd.SysProcAttr)
	require.NotZero(t, cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW)
	require.True(t, cmd.SysProcAttr.HideWindow)

	existing := exec.CommandContext(context.Background(), "burrow.exe", "--version")
	existing.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	HideWindow(existing)
	require.NotZero(t, existing.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP)
	require.Zero(t, existing.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS)
	require.NotZero(t, existing.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW)
	require.True(t, existing.SysProcAttr.HideWindow)
}
