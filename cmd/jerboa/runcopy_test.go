package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

func copyDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "css"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), bytes.Repeat([]byte("x"), 3<<20), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "css", "a.css"), []byte("a{}"), 0o644))
	return dir
}

func TestResolveRunVolumes_Copy(t *testing.T) {
	dir := copyDir(t)
	named, copies, shares, err := resolveRunVolumes([]string{"data:/data", dir + ":/srv:copy,ro"})
	require.Empty(t, shares)
	require.NoError(t, err)
	require.Equal(t, []api.VolumeMountSpec{{Name: "data", GuestPath: "/data"}}, named)
	require.Len(t, copies, 1)
	require.Equal(t, "/srv", copies[0].guest)
	require.True(t, copies[0].readOnly)
	require.Len(t, copies[0].files, 3, "two files and a directory")
	size := copyVolumeSize(copies[0].files)
	require.Equal(t, int64(0), size%(1<<20))
	require.GreaterOrEqual(t, size, int64(3<<20+copySlack))

	_, _, _, err = resolveRunVolumes([]string{filepath.Join(dir, "missing") + ":/srv:copy"})
	require.Error(t, err, "a folder that cannot be listed is refused before anything is made")
	require.ErrorContains(t, err, ":/srv:copy", "the error names the -v value")
	require.NotContains(t, err.Error(), "--from-dir")
}

func TestResolveRunVolumes_Shared(t *testing.T) {
	dir := copyDir(t)
	t.Chdir(dir)
	named, copies, shares, err := resolveRunVolumes([]string{"./css:/srv:ro", dir + ":/data"})
	require.NoError(t, err)
	require.Empty(t, named)
	require.Empty(t, copies, "a live folder is not read by the CLI")
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, []api.SharedFolderSpec{
		{HostPath: filepath.Join(cwd, "css"), GuestPath: "/srv", ReadOnly: true},
		{HostPath: dir, GuestPath: "/data"},
	}, shares, "relative paths are made absolute for the daemon")

	_, _, _, err = resolveRunVolumes([]string{"./index.html:/srv"})
	require.ErrorContains(t, err, "not a directory")
	_, _, _, err = resolveRunVolumes([]string{"./missing:/srv"})
	require.ErrorContains(t, err, "./missing:/srv")
}

func TestRequireSharedFolders(t *testing.T) {
	fdIsolate(t)
	shares := []api.SharedFolderSpec{{HostPath: "/h/site", GuestPath: "/srv"}}
	for _, tc := range []struct {
		version map[string]string
		err     string
	}{
		{map[string]string{"version": "0.1.1", "volume_copy": "1"}, "-v /h/site:/srv:copy"},
		{map[string]string{"version": "0.2.0", "shared_folders": "1"}, ""},
	} {
		d := fdNew(t).on("Daemon.Version", fdOK(tc.version))
		c, err := api.Dial(d.endpoint)
		require.NoError(t, err)
		cmd, _ := copyCmd(t)
		err = requireSharedFolders(cmd, c, shares)
		_ = c.Close()
		if tc.err == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, tc.err)
		}
		cmd, _ = copyCmd(t)
		require.NoError(t, requireSharedFolders(cmd, nil, nil), "no folder, no question")
	}
}

func copyCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	return cmd, &out
}

func TestMakeCopyVolumes(t *testing.T) {
	fdIsolate(t)
	dir := copyDir(t)
	_, copies, _, err := resolveRunVolumes([]string{dir + ":/srv:copy"})
	require.NoError(t, err)
	dial := func(d *fdDaemon) *api.Client {
		c, err := api.Dial(d.endpoint)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	vol := map[string]any{"id": "copy-x", "disk_path": "/v/copy-x/disk.img", "size_bytes": 1 << 26, "label": "copy-x"}

	// A daemon that would not remove the volume with its VM makes none.
	old := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.1.1"}))
	cmd, _ := copyCmd(t)
	_, _, err = makeCopyVolumes(cmd, &old.endpoint, dial(old), copies)
	require.ErrorContains(t, err, "update it to use DIR:/path:copy")
	require.Zero(t, old.count("Volume.Create"))

	// A seed that fails removes the volume it was for.
	failing := fdNew(t).
		on("Daemon.Version", fdOK(map[string]string{"version": "dev", "volume_copy": "1"})).
		on("Volume.Create", fdOK(vol)).
		on("Volume.Get", fdOK(vol)).
		on("Volume.Seed", func(int, api.Request) fdReply {
			return fdReply{drain: true, rpcErr: &api.RPCError{Code: -32000, Message: "disk full"}}
		}).
		on("Volume.Remove", fdOK(map[string]string{}))
	cmd, _ = copyCmd(t)
	_, _, err = makeCopyVolumes(cmd, &failing.endpoint, dial(failing), copies)
	require.ErrorContains(t, err, "disk full")
	require.Equal(t, 1, failing.count("Volume.Remove"))
	var created api.VolumeCreateParams
	failing.params("Volume.Create", 0, &created)
	require.True(t, created.Ephemeral)
	require.Equal(t, copyVolumeSize(copies[0].files), created.SizeBytes)

	// A seeded volume is mounted by name; what is printed goes to stderr,
	// so the VM's ID stays alone on stdout.
	ok := fdNew(t).
		on("Daemon.Version", fdOK(map[string]string{"version": "dev", "volume_copy": "1"})).
		on("Volume.Create", fdOK(vol)).
		on("Volume.Get", fdOK(vol)).
		on("Volume.Seed", func(int, api.Request) fdReply {
			return fdReply{drain: true, result: map[string]any{"size_bytes": 1 << 26}}
		}).
		on("Volume.Remove", fdOK(map[string]string{}))
	cmd, out := copyCmd(t)
	mounts, drop, err := makeCopyVolumes(cmd, &ok.endpoint, dial(ok), copies)
	require.NoError(t, err)
	require.Len(t, mounts, 1)
	require.Regexp(t, `^copy-[0-9a-f]{12}$`, mounts[0].Name)
	require.Equal(t, "/srv", mounts[0].GuestPath)
	require.Empty(t, out.String())
	drop()
	require.Equal(t, 1, ok.count("Volume.Remove"), "a run the daemon refuses removes the volume")
}

// Ctrl-C while a run copies folders ends the run's context, not the
// process, so the run can remove what it made; afterwards the command's
// own context is back.
func TestCopyInterruptible(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a process cannot send itself an interrupt on Windows")
	}
	cmd, _ := copyCmd(t)
	orig := cmd.Context()
	ctx, stop := copyInterruptible(cmd, true)
	require.Equal(t, ctx, cmd.Context())
	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, self.Signal(os.Interrupt))
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt did not end the run's context")
	}
	stop()
	require.Equal(t, orig, cmd.Context())
	require.NoError(t, orig.Err())

	same, stop := copyInterruptible(cmd, false)
	stop()
	require.Equal(t, orig, same, "a run without copies keeps the process's handling")
}
