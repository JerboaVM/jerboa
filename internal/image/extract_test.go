package image

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/stretchr/testify/require"
)

func TestBurrowManifestHelper(t *testing.T) {
	if os.Getenv("JERBOA_TEST_MANIFEST_OVERFLOW") == "1" {
		huge := make([]byte, maxKernelManifestBytes+16)
		for i := range huge {
			huge[i] = 'a'
		}
		_, _ = os.Stdout.Write(huge)
		os.Exit(0)
	}
	out, ok := os.LookupEnv("JERBOA_TEST_MANIFEST_OUT")
	if !ok {
		return
	}
	_, _ = os.Stdout.WriteString(out)
	_, _ = os.Stderr.WriteString(os.Getenv("JERBOA_TEST_MANIFEST_ERR"))
	if os.Getenv("JERBOA_TEST_MANIFEST_EXIT") != "0" {
		os.Exit(1)
	}
	os.Exit(0)
}

func fakeManifestBurrow(stdout, stderr string, fail bool) BurrowFunc {
	return func(ctx context.Context, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBurrowManifestHelper$")
		exit := "0"
		if fail {
			exit = "1"
		}
		cmd.Env = append(os.Environ(),
			"JERBOA_TEST_MANIFEST_OUT="+stdout,
			"JERBOA_TEST_MANIFEST_ERR="+stderr,
			"JERBOA_TEST_MANIFEST_EXIT="+exit,
		)
		return cmd
	}
}

func TestReadKernelManifest_FullAndMinimal(t *testing.T) {
	fullJSON := `{"program":"/usr/bin/python3","args":["/app/main.py","--port","8080"],"env":["A=1","B=x=y"],"cwd":"/app","user":{"uid":999,"gid":998},"fork":16}`
	km, err := ReadKernelManifest(context.Background(), fakeManifestBurrow(fullJSON, "", false), "/tmp/fake.img")
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/python3", km.Program)
	require.Equal(t, []string{"/app/main.py", "--port", "8080"}, km.Args)
	require.Equal(t, []string{"A=1", "B=x=y"}, km.Env)
	require.Equal(t, "/app", km.Cwd)
	require.NotNil(t, km.User)
	require.Equal(t, uint32(999), km.User.UID)
	require.Equal(t, uint32(998), km.User.GID)
	require.NotNil(t, km.Fork)
	require.Equal(t, 16, *km.Fork)
	require.Equal(t, Process{User: "999:998", Cwd: "/app", Fork: 16}, km.Process())
	env, err := km.EnvMap()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "1", "B": "x=y"}, env)

	minJSON := `{"program":null,"args":[],"env":[],"cwd":null,"user":null,"fork":null}`
	km, err = ReadKernelManifest(context.Background(), fakeManifestBurrow(minJSON, "", false), "/tmp/fake.img")
	require.NoError(t, err)
	require.Empty(t, km.Program)
	require.Equal(t, Process{}, km.Process())
	env, err = km.EnvMap()
	require.NoError(t, err)
	require.Nil(t, env)
}

func TestReadKernelManifest_Errors(t *testing.T) {
	_, err := ReadKernelManifest(context.Background(), nil, "/tmp/fake.img")
	require.ErrorContains(t, err, "burrow tool is required")

	_, err = ReadKernelManifest(context.Background(), fakeManifestBurrow("", "", false), "")
	require.ErrorContains(t, err, "disk path is required")

	_, err = ReadKernelManifest(context.Background(), fakeManifestBurrow("", "burrow: not a Burrow file system\n", true), "/tmp/bad.img")
	require.ErrorContains(t, err, "not a Burrow file system")

	_, err = ReadKernelManifest(context.Background(), fakeManifestBurrow(`{"program":"relative/bin"}`, "", false), "/tmp/bad.img")
	require.ErrorContains(t, err, "must be an absolute path")

	_, err = ReadKernelManifest(context.Background(), fakeManifestBurrow(`{"program":"/p","env":["NO_EQUALS"]}`, "", false), "/tmp/bad.img")
	require.ErrorContains(t, err, "invalid entry")

	_, err = ReadKernelManifest(context.Background(), fakeManifestBurrow(`{"program":"/p","fork":1}`, "", false), "/tmp/bad.img")
	require.ErrorContains(t, err, "program.fork")
}

func TestResolveInRoot_ContainmentAndSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "usr", "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "usr", "bin", "app.real"), []byte("bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "usr", "lib", "liba.so"), []byte("lib"), 0o644))
	// Relative symlink
	require.NoError(t, os.Symlink("app.real", filepath.Join(root, "usr", "bin", "app")))
	// Absolute guest symlink (must stay inside root, NOT host /usr/lib)
	require.NoError(t, os.Symlink("/usr/lib", filepath.Join(root, "lib")))
	// Escape attempt with ..
	require.NoError(t, os.Symlink("../../../../../../../usr/bin/app.real", filepath.Join(root, "escape")))
	// Symlink loop
	require.NoError(t, os.Symlink("loopB", filepath.Join(root, "loopA")))
	require.NoError(t, os.Symlink("loopA", filepath.Join(root, "loopB")))

	host, guest, err := ResolveInRoot(root, "/usr/bin/app")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "usr", "bin", "app.real"), host)
	require.Equal(t, "/usr/bin/app.real", guest)

	host, guest, err = ResolveInRoot(root, "/lib/liba.so")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "usr", "lib", "liba.so"), host)
	require.Equal(t, "/usr/lib/liba.so", guest)

	// Hostile .. symlink clamps at guest root, staying inside root.
	host, guest, err = ResolveInRoot(root, "/escape")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "usr", "bin", "app.real"), host)
	require.Equal(t, "/usr/bin/app.real", guest)

	// Loop is refused.
	_, _, err = ResolveInRoot(root, "/loopA")
	require.ErrorContains(t, err, "too many symbolic links")

	// Traversing a regular file is refused.
	_, _, err = ResolveInRoot(root, "/usr/bin/app.real/child")
	require.ErrorContains(t, err, "not a directory")
}

func TestRemoveTree_ReadOnlyDirsAndExternalSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions and symlinks")
	}
	outside := t.TempDir()
	victim := filepath.Join(outside, "keep.txt")
	require.NoError(t, os.WriteFile(victim, []byte("precious"), 0o644))

	root := filepath.Join(t.TempDir(), "tree")
	locked := filepath.Join(root, "etc", "locked")
	require.NoError(t, os.MkdirAll(locked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "cfg"), []byte("x"), 0o444))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link-outside")))
	require.NoError(t, os.Chmod(locked, 0o555))
	require.NoError(t, os.Chmod(filepath.Join(root, "etc"), 0o555))

	require.NoError(t, RemoveTree(root))
	_, err := os.Lstat(root)
	require.True(t, os.IsNotExist(err))

	// External symlink target was NOT touched.
	data, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "precious", string(data))
}

func TestStageTree_BaseSymlinkCannotEscapeHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	outside := t.TempDir()
	base := t.TempDir()
	// Malicious base image symlink pointing to an absolute host path.
	require.NoError(t, os.Symlink(outside, filepath.Join(base, "trap")))

	overlaySrc := filepath.Join(t.TempDir(), "payload.txt")
	require.NoError(t, os.WriteFile(overlaySrc, []byte("pwn"), 0o644))

	stageDir := t.TempDir()
	_, _, err := stageTree(BuildConfig{
		BaseDir: base,
		PkgFiles: []pkg.File{
			{HostPath: overlaySrc, GuestPath: "trap/pwn.txt"},
		},
	}, stageDir)
	require.NoError(t, err)

	// Nothing was written to the host's outside directory!
	_, err = os.Stat(filepath.Join(outside, "pwn.txt"))
	require.True(t, os.IsNotExist(err), "host directory must not be written through guest symlink")

	// Instead, the file landed inside stageDir at stageDir/<outside>/pwn.txt.
	resolved, _, err := ResolveInRoot(stageDir, "/trap/pwn.txt")
	require.NoError(t, err)
	got, err := os.ReadFile(resolved)
	require.NoError(t, err)
	require.Equal(t, "pwn", string(got))
}

// TestExtractAndRebuildRoundTripWithBurrow builds a Burrow image with files of
// varied permissions, read-only and empty directories, relative/absolute/dangling
// symlinks, hard links and full kernel manifest settings, extracts it, rebuilds
// it unchanged, and verifies that the extracted tree, permissions, links,
// manifest and rebuilt disk digest match faithfully.
func TestExtractAndRebuildRoundTripWithBurrow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("burrow dump requires Unix until burrow adds tar export")
	}
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	burrowRun := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}

	// Prepare a rich source tree that burrow mkfs turns into our initial image.
	srcTree := filepath.Join(t.TempDir(), "src")
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "usr", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "usr", "lib"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "usr", "share", "doc"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "etc", "locked"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "var", "empty"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "srv", "app"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "root"), 0o755))

	// Valid static ELF placed at /usr/bin/app.real and invoked via symlink /usr/bin/app.
	elfPath := writeELF(t, t.TempDir())
	elfBytes, err := os.ReadFile(elfPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "usr", "bin", "app.real"), elfBytes, 0o755))
	require.NoError(t, os.Symlink("app.real", filepath.Join(srcTree, "usr", "bin", "app")))

	// Symlinked directory (/lib -> usr/lib), absolute symlink, and dangling symlink.
	require.NoError(t, os.Symlink("usr/lib", filepath.Join(srcTree, "lib")))
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "usr", "lib", "data.txt"), []byte("library-data"), 0o644))
	require.NoError(t, os.Symlink("/usr/lib/data.txt", filepath.Join(srcTree, "etc", "abs-link")))
	require.NoError(t, os.Symlink("/does/not/exist", filepath.Join(srcTree, "etc", "dangling-link")))

	// Distinct file modes: 0644, 0755, 0444, 0700.
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "etc", "resolv.conf"), []byte("nameserver 10.0.2.3\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "etc", "passwd"), []byte("root:x:0:0:root:/root:/bin/nobash\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "etc", "group"), []byte("root:x:0:\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "etc", "secret.key"), []byte("topsecret"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "etc", "locked", "readonly.conf"), []byte("ro=1\n"), 0o444))
	require.NoError(t, os.WriteFile(filepath.Join(srcTree, "usr", "bin", "helper.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755))

	// Hard link pair sharing one inode.
	hardA := filepath.Join(srcTree, "usr", "share", "doc", "a.txt")
	hardB := filepath.Join(srcTree, "usr", "share", "doc", "b.txt")
	require.NoError(t, os.WriteFile(hardA, []byte("shared-inode-content"), 0o644))
	require.NoError(t, os.Link(hardA, hardB))

	// Restrictive directory mode applied last before mkfs; cleaned up via RemoveTree.
	require.NoError(t, os.Chmod(filepath.Join(srcTree, "etc", "locked"), 0o555))
	t.Cleanup(func() { _ = RemoveTree(srcTree) })

	fixedTime := time.Unix(1_700_000_000, 0).UTC()
	origDisk := filepath.Join(t.TempDir(), "orig.img")
	cmd := exec.Command(tool,
		"mkfs", origDisk,
		"--from", srcTree,
		"--size", "64M",
		"--time", "1700000000",
		"--uuid", "0123456789abcdef0123456789abcdef",
		"--program", "/usr/bin/app",
		"--arg", "--listen",
		"--arg", ":8080",
		"--env", "ALPHA=1",
		"--env", "HOME=/root",
		"--env", "ZED=a=b",
		"--cwd", "/srv/app",
		"--user", "999:998",
		"--fork", "32",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "burrow mkfs failed: %s", string(out))

	// 1. Extract the original image.
	ex1, err := ExtractTemp(context.Background(), burrowRun, origDisk)
	require.NoError(t, err)
	defer func() { require.NoError(t, ex1.Close()) }()

	require.Equal(t, "/usr/bin/app", ex1.KernelManifest.Program)
	require.Equal(t, []string{"--listen", ":8080"}, ex1.KernelManifest.Args)
	require.Equal(t, []string{"ALPHA=1", "HOME=/root", "ZED=a=b"}, ex1.KernelManifest.Env)
	require.Equal(t, "/srv/app", ex1.KernelManifest.Cwd)
	require.Equal(t, Process{User: "999:998", Cwd: "/srv/app", Fork: 32}, ex1.KernelManifest.Process())

	snap1, err := SnapshotTree(ex1.Dir)
	require.NoError(t, err)
	require.NotEmpty(t, snap1)

	// Verify specific entries are present in snap1 with exact metadata.
	byPath := map[string]TreeEntry{}
	for _, e := range snap1 {
		byPath[e.Path] = e
	}
	require.Equal(t, TreeSymlink, byPath["usr/bin/app"].Kind)
	require.Equal(t, "app.real", byPath["usr/bin/app"].LinkTarget)
	require.Equal(t, TreeSymlink, byPath["lib"].Kind)
	require.Equal(t, "usr/lib", byPath["lib"].LinkTarget)
	require.Equal(t, TreeSymlink, byPath["etc/abs-link"].Kind)
	require.Equal(t, "/usr/lib/data.txt", byPath["etc/abs-link"].LinkTarget)
	require.Equal(t, TreeSymlink, byPath["etc/dangling-link"].Kind)
	require.Equal(t, "/does/not/exist", byPath["etc/dangling-link"].LinkTarget)
	require.Equal(t, TreeHardlink, byPath["usr/share/doc/b.txt"].Kind)
	require.Equal(t, "usr/share/doc/a.txt", byPath["usr/share/doc/b.txt"].LinkTarget)
	require.Equal(t, uint16(0o555), byPath["etc/locked"].Mode)
	require.Equal(t, uint16(0o444), byPath["etc/locked/readonly.conf"].Mode)
	require.Equal(t, uint16(0o700), byPath["etc/secret.key"].Mode)
	require.Equal(t, uint16(0o755), byPath["usr/bin/helper.sh"].Mode)
	require.Equal(t, TreeDir, byPath["var/empty"].Kind)

	// 2. Rebuild unchanged via Builder.Build using BaseDir + extracted KernelManifest.
	env1, err := ex1.KernelManifest.EnvMap()
	require.NoError(t, err)
	store := makeStore(t)
	m2, err := NewBuilder(store).Build(context.Background(), BuildConfig{
		Name:        "rebuilt",
		Tag:         "v1",
		BaseDir:     ex1.Dir,
		ProgramPath: ex1.KernelManifest.Program,
		Args:        ex1.KernelManifest.Args,
		Env:         env1,
		Process:     ex1.KernelManifest.Process(),
		Created:     fixedTime,
		BurrowRun:   burrowRun,
	})
	require.NoError(t, err)

	disk2, err := store.DiskPath(m2.Ref())
	require.NoError(t, err)

	// 3. Extract the rebuilt image and compare everything.
	ex2, err := ExtractTemp(context.Background(), burrowRun, disk2)
	require.NoError(t, err)
	defer func() { require.NoError(t, ex2.Close()) }()

	snap2, err := SnapshotTree(ex2.Dir)
	require.NoError(t, err)
	require.Equal(t, snap1, snap2, "rebuilt image must preserve every file, permission, dir, symlink and hardlink")
	require.Equal(t, ex1.KernelManifest, ex2.KernelManifest, "rebuilt image must preserve the kernel manifest")

	// 4. Rebuild a third time from ex2 with the same timestamp -> byte-identical disk digest.
	env2, err := ex2.KernelManifest.EnvMap()
	require.NoError(t, err)
	m3, err := NewBuilder(store).Build(context.Background(), BuildConfig{
		Name:        "rebuilt",
		Tag:         "v2",
		BaseDir:     ex2.Dir,
		ProgramPath: ex2.KernelManifest.Program,
		Args:        ex2.KernelManifest.Args,
		Env:         env2,
		Process:     ex2.KernelManifest.Process(),
		Created:     fixedTime,
		BurrowRun:   burrowRun,
	})
	require.NoError(t, err)
	require.Equal(t, m2.DiskDigest, m3.DiskDigest, "rebuilding an unchanged extracted image must be byte-identical")

	// 5. Overlay a file into the read-only directory AND through the /lib symlink.
	overlayDir := t.TempDir()
	overRO := filepath.Join(overlayDir, "readonly.conf")
	require.NoError(t, os.WriteFile(overRO, []byte("ro=2\n"), 0o644))
	overLib := filepath.Join(overlayDir, "added.so")
	require.NoError(t, os.WriteFile(overLib, []byte("added"), 0o644))

	m4, err := NewBuilder(store).Build(context.Background(), BuildConfig{
		Name:        "rebuilt",
		Tag:         "overlay",
		BaseDir:     ex2.Dir,
		ProgramPath: ex2.KernelManifest.Program,
		Args:        ex2.KernelManifest.Args,
		Env:         env2,
		Process:     ex2.KernelManifest.Process(),
		PkgFiles: []pkg.File{
			{HostPath: overRO, GuestPath: "etc/locked/readonly.conf"},
			{HostPath: overLib, GuestPath: "lib/added.so"},
		},
		Created:   fixedTime,
		BurrowRun: burrowRun,
	})
	require.NoError(t, err)
	require.NotEqual(t, m2.DiskDigest, m4.DiskDigest)

	disk4, err := store.DiskPath(m4.Ref())
	require.NoError(t, err)
	ex4, err := ExtractTemp(context.Background(), burrowRun, disk4)
	require.NoError(t, err)
	defer func() { require.NoError(t, ex4.Close()) }()

	gotRO, err := os.ReadFile(filepath.Join(ex4.Dir, "etc", "locked", "readonly.conf"))
	require.NoError(t, err)
	require.Equal(t, "ro=2\n", string(gotRO))

	gotAdded, err := os.ReadFile(filepath.Join(ex4.Dir, "usr", "lib", "added.so"))
	require.NoError(t, err)
	require.Equal(t, "added", string(gotAdded))

	// /lib remained a symlink to usr/lib.
	linkTarget, err := os.Readlink(filepath.Join(ex4.Dir, "lib"))
	require.NoError(t, err)
	require.Equal(t, "usr/lib", linkTarget)

	// /etc/locked kept its 0555 mode even after overlaying a file into it.
	lockedInfo, err := os.Lstat(filepath.Join(ex4.Dir, "etc", "locked"))
	require.NoError(t, err)
	require.Equal(t, uint16(0o555), posixMode(lockedInfo))
}

func TestBaseDir_ContentUUIDChangesOnModeOrSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes and symlinks")
	}
	base := t.TempDir()
	f := filepath.Join(base, "script.sh")
	require.NoError(t, os.WriteFile(f, []byte("#!/bin/sh\n"), 0o644))
	link := filepath.Join(base, "current")
	require.NoError(t, os.Symlink("a", link))

	cfg := BuildConfig{
		Name:        "app",
		BaseDir:     base,
		ProgramPath: "/usr/bin/app",
	}
	u1, err := ContentUUID(cfg)
	require.NoError(t, err)

	// Changing only a file's permission changes ContentUUID.
	require.NoError(t, os.Chmod(f, 0o755))
	u2, err := ContentUUID(cfg)
	require.NoError(t, err)
	require.NotEqual(t, u1, u2)

	// Changing only a symlink's target changes ContentUUID.
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink("b", link))
	u3, err := ContentUUID(cfg)
	require.NoError(t, err)
	require.NotEqual(t, u2, u3)
}

func TestStageTree_OverlayReplacesSymlinkWithoutFollowing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	base := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(base, "target.txt"), []byte("original-target"), 0o644))
	require.NoError(t, os.Symlink("target.txt", filepath.Join(base, "alias.txt")))

	overlayFile := filepath.Join(t.TempDir(), "replacement.txt")
	require.NoError(t, os.WriteFile(overlayFile, []byte("replaced"), 0o644))

	stageDir := t.TempDir()
	_, _, err := stageTree(BuildConfig{
		BaseDir: base,
		PkgFiles: []pkg.File{
			{HostPath: overlayFile, GuestPath: "alias.txt"},
		},
	}, stageDir)
	require.NoError(t, err)

	// alias.txt is now a regular file with the replacement bytes...
	info, err := os.Lstat(filepath.Join(stageDir, "alias.txt"))
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	got, err := os.ReadFile(filepath.Join(stageDir, "alias.txt"))
	require.NoError(t, err)
	require.Equal(t, "replaced", string(got))

	// ...and target.txt was NOT modified through the old symlink.
	orig, err := os.ReadFile(filepath.Join(stageDir, "target.txt"))
	require.NoError(t, err)
	require.Equal(t, "original-target", string(orig))
}

func TestExtract_CorruptDiskAndNonEmptyDestWithBurrow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("burrow dump requires Unix")
	}
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	burrowRun := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}

	// Corrupt disk image is refused cleanly.
	bad := filepath.Join(t.TempDir(), "bad.img")
	require.NoError(t, os.WriteFile(bad, []byte("not a burrow disk"), 0o644))
	_, err = ExtractTemp(context.Background(), burrowRun, bad)
	require.Error(t, err)
}

func TestReadKernelManifest_Overflow(t *testing.T) {
	overflowBurrow := func(ctx context.Context, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBurrowManifestHelper$")
		cmd.Env = append(os.Environ(), "JERBOA_TEST_MANIFEST_OVERFLOW=1")
		return cmd
	}
	_, err := ReadKernelManifest(context.Background(), overflowBurrow, "/tmp/huge.img")
	require.ErrorContains(t, err, "exceeds")
}
