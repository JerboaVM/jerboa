//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// magicBurrow formats a volume as an empty Burrow file system: its magic.
func magicBurrow(ctx context.Context, args ...string) *exec.Cmd {
	if len(args) >= 2 && args[0] == "mkfs" {
		return exec.CommandContext(ctx, "sh", "-c", `printf BURROWFS > "$0"`, args[1])
	}
	return exec.CommandContext(ctx, "true")
}

func ephemeralEnv(t *testing.T) *faultEnv {
	t.Helper()
	e := newFaultEnv(t)
	e.s.burrow = magicBurrow
	return e
}

func volumeExists(t *testing.T, e *faultEnv, name string) bool {
	t.Helper()
	_, err := e.vols.Get(name)
	return err == nil
}

// A copied folder's volume goes with the last VM that mounts it; a named
// volume never does.
func TestEphemeralVolumes_GoWithTheirVM(t *testing.T) {
	e := ephemeralEnv(t)
	_, err := e.vols.CreateEphemeral("copy-1", 1<<20)
	require.NoError(t, err)
	_, err = e.vols.Create("data", 1<<20)
	require.NoError(t, err)

	mounts := []api.VolumeMountSpec{{Name: "copy-1", GuestPath: "/srv"}, {Name: "data", GuestPath: "/data"}}
	a, rpcErr := e.run(api.RunParams{Name: "a", Volumes: mounts})
	require.Nil(t, rpcErr)
	b, rpcErr := e.run(api.RunParams{Name: "b", Volumes: mounts[:1]})
	require.Nil(t, rpcErr)

	ctx := context.Background()
	require.NoError(t, e.mgr.Stop(ctx, a.ID))
	require.NoError(t, e.s.removeVM(ctx, a.ID))
	require.True(t, volumeExists(t, e, "copy-1"), "another VM still mounts it")

	require.NoError(t, e.mgr.Stop(ctx, b.ID))
	require.NoError(t, e.s.removeVM(ctx, b.ID))
	require.False(t, volumeExists(t, e, "copy-1"))
	require.True(t, volumeExists(t, e, "data"), "a named volume outlives its VMs")
}

// One a client made for a run it never finished goes when the daemon
// starts; one a VM mounts stays.
func TestEphemeralVolumes_SweptWhenUnmounted(t *testing.T) {
	e := ephemeralEnv(t)
	_, err := e.vols.CreateEphemeral("copy-stray", 1<<20)
	require.NoError(t, err)
	_, err = e.vols.CreateEphemeral("copy-used", 1<<20)
	require.NoError(t, err)
	_, err = e.vols.Create("data", 1<<20)
	require.NoError(t, err)
	_, rpcErr := e.run(api.RunParams{Volumes: []api.VolumeMountSpec{{Name: "copy-used", GuestPath: "/srv"}}})
	require.Nil(t, rpcErr)

	e.s.sweepEphemeralVolumes()
	require.False(t, volumeExists(t, e, "copy-stray"))
	require.True(t, volumeExists(t, e, "copy-used"))
	require.True(t, volumeExists(t, e, "data"))
}
