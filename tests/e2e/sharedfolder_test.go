//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// requireSharedFolders skips the test unless the suite's Spark shares host
// folders live: Spark 0.3.0, the one spark.lock pins, and later do. An
// older Spark given with JERBOA_E2E_SPARK does not.
func requireSharedFolders(t *testing.T) {
	t.Helper()
	if !suiteSparkCaps(t).SharedFolders {
		t.Skipf("%s does not announce shared_folders (Spark before 0.3.0 has none): use the Spark that spark.lock pins", suite.spark)
	}
}

// TestSharedFoldersRefused asks for a live host folder where it cannot be
// had (a Spark without shared folders): the run is refused
// before anything is created, and the error points at :copy.
func TestSharedFoldersRefused(t *testing.T) {
	if suiteSparkCaps(t).SharedFolders {
		t.Skipf("%s shares host folders: TestSharedFolders runs instead", suite.spark)
	}
	e := newEnv(t)
	e.buildFSProbe("fsprobe", "")
	netName, _ := e.network()
	dir := hostFolder(t, filepath.Join(e.root, "share"), map[string]string{"a.txt": "a"})
	out := e.fails("run", "fsprobe", "--network", netName, "--name", "shared", "-v", dir+":/mnt/a")
	require.Contains(t, out, ":copy", "the refusal says how to have the folder in the VM instead")
	require.Empty(t, e.ps(), "a refused run leaves no VM")
	require.Empty(t, e.copyVolumes())

	// The same in a compose file, relative to it.
	file := filepath.Join(e.root, "stack", "compose.yaml")
	require.NoError(t, os.MkdirAll(filepath.Join(e.root, "stack", "site"), 0o755))
	yaml := fmt.Sprintf(`version: "1"
services:
  web:
    image: fsprobe
    networks: [app]
    ports:
      - "127.0.0.1:%d:8080"
    volumes:
      - ./site:/mnt/a
networks:
  app:
    driver: bridge
    subnet: %s
`, freePort(t), composeSubnet())
	require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
	res := e.run("compose", "up", file)
	require.NotZerof(t, res.code, "compose up with a live host folder must fail here:\n%s", res.all())
	require.Contains(t, res.all(), ":copy")
	for _, v := range e.tryPS() {
		require.NotEqualf(t, "running", v.State, "VM %s runs after a refused compose up", v.ID)
	}
	_ = e.run("compose", "down", file)
}

// TestSharedFolders shares host folders with a VM live, over Spark's
// virtio-9p: changes on either side are seen by the other at once, a
// read-only folder refuses writes, nothing the guest does leaves the
// folder, compose takes the folder relative to its file, and a VM with
// shared folders is not snapshotted.
func TestSharedFolders(t *testing.T) {
	requireSharedFolders(t)
	e := newEnv(t)
	e.buildFSProbe("fsprobe", "")
	netName, _ := e.network()
	root := filepath.Join(e.root, "shares")
	rw := hostFolder(t, filepath.Join(root, "rw"), map[string]string{"host.txt": "from the host"})
	ro := hostFolder(t, filepath.Join(root, "ro"), map[string]string{"host.txt": "read only"})
	// Beside the folders, never inside: what the guest must not reach.
	sentinel := filepath.Join(root, "sentinel.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("host secret"), 0o600))

	g := e.startGuest(guestOpts{name: "shared", image: "fsprobe", network: netName,
		args: []string{"-v", rw + ":/mnt/a", "-v", ro + ":/mnt/b:ro"}})

	t.Run("read-write in both directions", func(t *testing.T) {
		require.Equal(t, "from the host", g.cat("/mnt/a/host.txt").Data)
		require.True(t, g.put("/mnt/a/guest.txt", "from the guest").OK)
		data, err := os.ReadFile(filepath.Join(rw, "guest.txt"))
		require.NoError(t, err)
		require.Equal(t, "from the guest", string(data), "the guest's write is on the host at once")
		require.NoError(t, os.WriteFile(filepath.Join(rw, "host.txt"), []byte("changed on the host"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(rw, "later.txt"), []byte("made later"), 0o644))
		require.Equal(t, "changed on the host", g.cat("/mnt/a/host.txt").Data, "a change on the host is seen at once")
		require.Equal(t, "made later", g.cat("/mnt/a/later.txt").Data)
		require.True(t, g.fsCall("rm", map[string][]string{"path": {"/mnt/a/later.txt"}}).OK)
		require.NoFileExists(t, filepath.Join(rw, "later.txt"), "the guest's removal reaches the host")
	})

	t.Run("read-only refuses writes", func(t *testing.T) {
		require.Equal(t, "read only", g.cat("/mnt/b/host.txt").Data)
		w := g.put("/mnt/b/new.txt", "nope")
		require.False(t, w.OK, "a write to a :ro folder succeeded")
		require.NoFileExists(t, filepath.Join(ro, "new.txt"))
		w = g.put("/mnt/b/host.txt", "overwritten")
		require.False(t, w.OK, "an overwrite in a :ro folder succeeded")
		data, err := os.ReadFile(filepath.Join(ro, "host.txt"))
		require.NoError(t, err)
		require.Equal(t, "read only", string(data))
		require.False(t, g.symlink("x", "/mnt/b/link").OK, "a link was made in a :ro folder")
	})

	t.Run("nothing leaves the folder", func(t *testing.T) {
		// .. from the folder's root is the guest's own parent directory.
		up := g.ls("/mnt/a/..")
		require.True(t, up.OK, up.Error)
		require.NotContains(t, up.Names, "sentinel.txt", "the guest lists the host's parent of the folder")
		require.False(t, g.cat("/mnt/a/../sentinel.txt").OK)
		require.False(t, g.cat("/mnt/a/../../sentinel.txt").OK)

		if runtime.GOOS == "windows" {
			// A symbolic link needs a privilege the runner's user may not
			// have; a junction is the link that needs none.
			out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(rw, "dir-out"), root).CombinedOutput()
			require.NoErrorf(t, err, "mklink /J: %s", out)
			r := g.cat("/mnt/a/dir-out/sentinel.txt")
			require.False(t, r.OK, "a junction was followed out of the folder")
			require.NotContains(t, r.Data, "host secret")
			require.False(t, g.put("/mnt/a/dir-out/new.txt", "outside").OK, "a write went through a junction")
			require.NoFileExists(t, filepath.Join(root, "new.txt"))
			// Spark makes no links in a folder of a Windows host.
			require.False(t, g.symlink("../sentinel.txt", "/mnt/a/guest-rel").OK)
			return
		}

		// Links the host made that lead out of the folder.
		require.NoError(t, os.Symlink(sentinel, filepath.Join(rw, "abs-out")))
		require.NoError(t, os.Symlink("../sentinel.txt", filepath.Join(rw, "rel-out")))
		require.NoError(t, os.Symlink(root, filepath.Join(rw, "dir-out")))
		for _, p := range []string{"/mnt/a/abs-out", "/mnt/a/rel-out", "/mnt/a/dir-out/sentinel.txt"} {
			r := g.cat(p)
			require.NotContainsf(t, r.Data, "host secret", "%s reads the file outside the folder", p)
		}

		// Links the guest makes, then writes through: the host never
		// follows them.
		require.True(t, g.symlink("../sentinel.txt", "/mnt/a/guest-rel").OK)
		require.True(t, g.symlink(sentinel, "/mnt/a/guest-abs").OK)
		for _, p := range []string{"/mnt/a/guest-rel", "/mnt/a/guest-abs"} {
			r := g.cat(p)
			require.NotContainsf(t, r.Data, "host secret", "%s reads the file outside the folder", p)
			_ = g.put(p, "overwritten by the guest")
		}
		data, err := os.ReadFile(sentinel)
		require.NoError(t, err)
		require.Equal(t, "host secret", string(data), "a write through a link left the folder")
		// The guest's links are links on the host, with the target as
		// the guest wrote it.
		target, err := os.Readlink(filepath.Join(rw, "guest-rel"))
		require.NoError(t, err)
		require.Equal(t, "../sentinel.txt", target)
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		var names []string
		for _, en := range entries {
			names = append(names, en.Name())
		}
		require.ElementsMatch(t, []string{"rw", "ro", "sentinel.txt"}, names, "the guest made something beside the folder")
	})

	t.Run("a VM with shared folders is not snapshotted", func(t *testing.T) {
		res := e.run("snapshot", "create", g.id, "s1")
		require.NotZero(t, res.code, "a snapshot of a VM with shared folders was taken:\n%s", res.all())
		require.Contains(t, res.all(), "shares host folders live")
		require.Equal(t, "running", e.vmState(g.id), "the refused snapshot stopped the VM")
		require.Equal(t, "from the guest", g.cat("/mnt/a/guest.txt").Data)
		var snaps []map[string]any
		e.jsonOut(&snaps, "snapshot", "ls")
		require.Empty(t, snaps)
	})

	t.Run("the folder outlives the VM", func(t *testing.T) {
		e.stopAndRemove(g.id)
		data, err := os.ReadFile(filepath.Join(rw, "guest.txt"))
		require.NoError(t, err)
		require.Equal(t, "from the guest", string(data))
		require.Empty(t, e.copyVolumes(), "a shared folder made a volume")
	})

	t.Run("compose shares a folder relative to the compose file", func(t *testing.T) {
		dir := filepath.Join(e.root, "stack")
		hostFolder(t, filepath.Join(dir, "site"), map[string]string{"index.html": "compose site"})
		web := &guest{e: e, name: "web", port: freePort(t)}
		file := filepath.Join(dir, "compose.yaml")
		yaml := fmt.Sprintf(`version: "1"
services:
  web:
    image: fsprobe
    networks: [app]
    ports:
      - "127.0.0.1:%d:8080"
    volumes:
      - ./site:/mnt/a
      - ./site:/mnt/b:ro
networks:
  app:
    driver: bridge
    subnet: %s
`, web.port, composeSubnet())
		require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
		// From another directory: the folder is the compose file's, not
		// the caller's.
		e.ok("compose", "up", file)
		t.Cleanup(func() { _ = e.run("compose", "down", file) })
		for _, v := range e.ps() {
			e.vmIDs[v.ID] = true
			if strings.Contains(v.Name, "web") {
				web.id = v.ID
			}
		}
		web.waitReady()
		require.Equal(t, "compose site", web.cat("/mnt/a/index.html").Data)
		require.True(t, web.put("/mnt/a/from-guest.txt", "compose guest").OK)
		data, err := os.ReadFile(filepath.Join(dir, "site", "from-guest.txt"))
		require.NoError(t, err)
		require.Equal(t, "compose guest", string(data))
		require.False(t, web.put("/mnt/b/x.txt", "nope").OK, "the :ro service folder took a write")
		e.ok("compose", "down", file)
		require.Eventually(t, func() bool { return len(e.tryPS()) == 0 }, 60*time.Second, 300*time.Millisecond)
	})
}
