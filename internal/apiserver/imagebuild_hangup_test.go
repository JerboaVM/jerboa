//go:build linux

package apiserver_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/volume"
)

// stuckBurrow stands in for a burrow that takes a long time: it writes its
// process id to pidFile and sleeps. exec makes the sleep the process the
// daemon started, so ending the command ends the sleep.
func stuckBurrow(pidFile string) func(context.Context, ...string) *exec.Cmd {
	return func(ctx context.Context, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", `echo $$ > "$0.tmp" && mv "$0.tmp" "$0" && exec sleep 120`, pidFile)
	}
}

// startedPid waits for stuckBurrow to have started and returns its pid.
func startedPid(t *testing.T, pidFile string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "burrow did not start")
	return pid
}

// alive reports whether pid is a running process (not a zombie the daemon
// has yet to reap: exec.Cmd reaps it once killed).
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// A client that goes away during a build (Ctrl-C, a CLI killed by a
// timeout) used to leave the daemon assembling the image to the end:
// burrow ran on for minutes with the staged tree and the image on disk, for
// a reply nobody would read. Hanging up now ends burrow.
func TestImageBuild_ClientHangupEndsBurrow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in burrow is a shell script")
	}
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	pidFile := filepath.Join(t.TempDir(), "burrow.pid")
	client := startBuildServerWith(t, store, stuckBurrow(pidFile))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.ImageBuild(ctx, api.BuildParams{Name: "slow", Program: "app"},
			buildContextTar(t, map[string][]byte{"app": validBuildELF()}))
		done <- err
	}()
	pid := startedPid(t, pidFile)
	require.True(t, alive(pid))

	cancel()
	require.Error(t, <-done)
	require.Eventually(t, func() bool { return !alive(pid) }, 10*time.Second, 50*time.Millisecond,
		"burrow still runs after the client hung up")
	_, _, err = store.Get("slow:latest")
	require.Error(t, err, "no image is stored for a build whose client went away")
}

// Seeding holds the daemon's resource lock while burrow writes the volume:
// a client that goes away ends it too.
func TestVolumeSeed_ClientHangupEndsBurrow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in burrow is a shell script")
	}
	volStore, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	vol, err := volStore.Create("pgdata", 128)
	require.NoError(t, err)
	pidFile := filepath.Join(t.TempDir(), "burrow.pid")
	client := startSeedServerWith(t, volStore, stuckBurrow(pidFile))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.VolumeSeed(ctx, api.VolumeSeedParams{
			VolumeName: "pgdata", DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
		}, buildContextTar(t, map[string][]byte{"db/PG_VERSION": []byte("16")}))
		done <- err
	}()
	pid := startedPid(t, pidFile)

	cancel()
	require.Error(t, <-done)
	require.Eventually(t, func() bool { return !alive(pid) }, 10*time.Second, 50*time.Millisecond,
		"burrow still runs after the client hung up")
}
