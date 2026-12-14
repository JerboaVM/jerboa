//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// hostFolder makes a folder of files on the host for a run to copy or share.
func hostFolder(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(data), 0o644))
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return dir
}

// requireNoCopyVolumes fails while the daemon lists, or the disk holds, a
// volume of a copied folder.
func (e *env) requireNoCopyVolumes(why string) {
	e.t.Helper()
	require.Emptyf(e.t, e.copyVolumes(), "the daemon still lists a copied folder's volume %s", why)
	require.Emptyf(e.t, e.copyVolumeDirs(), "a copied folder's volume is still on disk %s", why)
}

// TestVolumeCopy runs VMs with -v DIR:/path:copy: the guest sees the folder
// as it was when the VM was created, in a volume of the VM's own that goes
// with the VM, whichever way the VM goes.
func TestVolumeCopy(t *testing.T) {
	e := newEnv(t)
	e.buildFSProbe("fsprobe", "")
	netName, _ := e.network()
	src := hostFolder(t, filepath.Join(e.root, "site"), map[string]string{
		"index.html":   "first version",
		"sub/deep.txt": "deep file",
	})

	t.Run("the guest sees the folder as it was, and the host is not changed", func(t *testing.T) {
		g := e.startGuest(guestOpts{name: "copy", image: "fsprobe", network: netName,
			args: []string{"-v", src + ":/mnt/a:copy", "-v", src + ":/mnt/b:copy,ro"}})
		require.Equal(t, "first version", g.cat("/mnt/a/index.html").Data)
		require.Equal(t, "deep file", g.cat("/mnt/a/sub/deep.txt").Data)
		require.Len(t, e.copyVolumes(), 2, "one volume per copied folder")

		// Later changes on the host are not seen.
		require.NoError(t, os.WriteFile(filepath.Join(src, "index.html"), []byte("second version"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("new"), 0o644))
		require.Equal(t, "first version", g.cat("/mnt/a/index.html").Data, "a change on the host after the start reached the copy")
		require.False(t, g.cat("/mnt/a/new.txt").OK, "a file made on the host after the start reached the copy")

		// The copy is the guest's: writable, and nothing goes back.
		require.True(t, g.put("/mnt/a/from-guest.txt", "guest").OK)
		require.Equal(t, "guest", g.cat("/mnt/a/from-guest.txt").Data)
		require.NoFileExists(t, filepath.Join(src, "from-guest.txt"), "a write in the copy reached the host")
		// ro is read-only.
		w := g.put("/mnt/b/x.txt", "nope")
		require.False(t, w.OK, "a write to a :copy,ro folder succeeded")
		require.Equal(t, "first version", g.cat("/mnt/b/index.html").Data)

		e.stopAndRemove(g.id)
		e.requireNoCopyVolumes("after jerboa rm")
		require.NoError(t, os.WriteFile(filepath.Join(src, "index.html"), []byte("first version"), 0o644))
		require.NoError(t, os.Remove(filepath.Join(src, "new.txt")))
	})

	t.Run("--rm removes the volume with the VM", func(t *testing.T) {
		g := e.startGuest(guestOpts{name: "auto", image: "fsprobe", network: netName,
			args: []string{"--rm", "-v", src + ":/mnt/a:copy"}})
		require.Len(t, e.copyVolumes(), 1)
		g.get("/exit?code=0")
		e.waitGone(g.name, 60*time.Second)
		require.Eventually(t, func() bool { return len(e.copyVolumes()) == 0 && len(e.copyVolumeDirs()) == 0 },
			30*time.Second, 200*time.Millisecond, "the volume of a --rm VM outlived it")
	})

	t.Run("a refused run removes the volumes it made", func(t *testing.T) {
		out := e.fails("run", "fsprobe", "--network", "no-such-network", "-v", src+":/mnt/a:copy")
		require.Contains(t, out, "no-such-network")
		e.requireNoCopyVolumes("after the daemon refused the run")

		// A run refused for its name, after the folders were copied.
		g := e.startGuest(guestOpts{name: "taken", image: "fsprobe", network: netName})
		out = e.fails("run", "fsprobe", "--network", netName, "--name", "taken", "-v", src+":/mnt/a:copy")
		require.Contains(t, out, "taken")
		e.requireNoCopyVolumes("after a run refused for its name")
		e.stopAndRemove(g.id)
	})

	t.Run("symbolic links are refused", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symbolic links need a privilege the runner's user may not have on Windows")
		}
		dir := hostFolder(t, filepath.Join(e.root, "links"), map[string]string{"a.txt": "a"})
		require.NoError(t, os.Symlink(filepath.Join(e.root, "fsprobe-files"), filepath.Join(dir, "outside")))
		out := e.fails("run", "fsprobe", "--network", netName, "-v", dir+":/mnt/a:copy")
		require.Contains(t, out, "links are not followed")
		require.Contains(t, out, dir+":/mnt/a:copy", "the error names the -v value")
		require.Empty(t, e.ps())
		e.requireNoCopyVolumes("after a folder with a link was refused")
	})

	t.Run("no orphan volumes after the daemon is killed", func(t *testing.T) {
		// A VM that runs with a copy when the daemon dies keeps it; the
		// daemon that adopts the VM removes the copy with it.
		g := e.startGuest(guestOpts{name: "kept", image: "fsprobe", network: netName,
			args: []string{"-v", src + ":/mnt/a:copy"}})
		e.killDaemon()
		e.startDaemon()
		require.Len(t, e.copyVolumes(), 1, "the copy of a VM that outlived the daemon must stay")
		if e.vmState(g.id) == "running" {
			require.Equal(t, "first version", g.cat("/mnt/a/index.html").Data)
			e.ok("stop", g.id)
			e.waitState(g.id, "stopped", 60*time.Second)
		}
		e.ok("rm", g.id)
		e.requireNoCopyVolumes("after the adopted VM was removed")

		// A run interrupted between copying a folder and registering its
		// VM: the daemon is killed as soon as the volume exists. Whatever
		// was registered by then, the daemon that starts next keeps only
		// the copies a VM mounts.
		big := filepath.Join(e.root, "big")
		require.NoError(t, os.MkdirAll(big, 0o755))
		blob := make([]byte, 1<<20)
		for i := 0; i < 64; i++ {
			require.NoError(t, os.WriteFile(filepath.Join(big, "f"+itoa(i)), blob, 0o644))
		}
		cmd := e.command(t.Context(), "run", "fsprobe", "--network", netName, "--name", "interrupted", "-v", big+":/mnt/a:copy")
		require.NoError(t, cmd.Start())
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		deadline := time.Now().Add(2 * time.Minute)
		for len(e.copyVolumeDirs()) == 0 && time.Now().Before(deadline) {
			select {
			case <-done:
				deadline = time.Now()
			default:
				time.Sleep(5 * time.Millisecond)
			}
		}
		before := e.copyVolumeDirs()
		e.killDaemon()
		<-done
		e.startDaemon()
		t.Logf("copies on disk when the daemon was killed: %d; VMs after it started again: %d; copies left: %d",
			len(before), len(e.tryPS()), len(e.copyVolumeDirs()))
		for _, v := range e.tryPS() {
			e.vmIDs[v.ID] = true
		}
		mounted := 0
		for _, v := range e.ps() {
			mounted += strings.Count(e.ok("inspect", v.ID), "copy-")
		}
		require.Lenf(t, e.copyVolumeDirs(), mounted, "the daemon keeps a copy no VM mounts: %v", e.copyVolumeDirs())
		for _, v := range e.ps() {
			if v.State == "running" {
				e.ok("stop", "--force", v.ID)
				e.waitState(v.ID, "stopped", 60*time.Second)
			}
			e.ok("rm", v.ID)
		}
		e.requireNoCopyVolumes("after every VM was removed")
	})
}
