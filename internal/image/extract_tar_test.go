package image

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/imageconfig"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/stretchr/testify/require"
)

func burrowSupportsTar(tool string) bool {
	out, err := exec.Command(tool, "--help").CombinedOutput()
	if err != nil {
		return false
	}
	s := string(out)
	return strings.Contains(s, "export") && strings.Contains(s, "--from-tar")
}

// writeSyntheticBaseTar builds a POSIX PAX tar containing rich entries that
// cannot even be represented on Windows or case-insensitive macOS hosts:
// per-file owners (0:0, 999:998, large PAX 10000000:10000001), setuid bit,
// read-only 0555 dir, case-sensitive siblings (README + readme), relative /
// absolute / dangling / long symlinks, and hard links.
func writeSyntheticBaseTar(t *testing.T, elfBytes []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "seed.tar")
	f, err := os.Create(p)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	stamp := time.Unix(1_700_000_000, 0).UTC()

	addDir := func(name string, mode int64, uid, gid int) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name + "/", Typeflag: tar.TypeDir, Mode: mode, Uid: uid, Gid: gid, ModTime: stamp, Format: tar.FormatPAX,
		}))
	}
	addFile := func(name string, data []byte, mode int64, uid, gid int) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeReg, Mode: mode, Uid: uid, Gid: gid, Size: int64(len(data)), ModTime: stamp, Format: tar.FormatPAX,
		}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	addSymlink := func(name, target string, uid, gid int) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777, Uid: uid, Gid: gid, ModTime: stamp, Format: tar.FormatPAX,
		}))
	}
	addHardlink := func(name, target string) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeLink, Linkname: target, Mode: 0o644, ModTime: stamp, Format: tar.FormatPAX,
		}))
	}

	addDir("usr", 0o755, 0, 0)
	addDir("usr/bin", 0o755, 0, 0)
	addDir("usr/lib", 0o755, 0, 0)
	addDir("usr/share", 0o755, 0, 0)
	addDir("etc", 0o755, 0, 0)
	addDir("etc/locked", 0o555, 999, 998)
	addDir("var", 0o755, 0, 0)
	addDir("var/empty", 0o755, 999, 998)
	addDir("srv", 0o755, 0, 0)
	addDir("srv/app", 0o755, 999, 998)
	addDir("root", 0o755, 0, 0)

	addFile("usr/bin/app.real", elfBytes, 0o755, 0, 0)
	addSymlink("usr/bin/app", "app.real", 0, 0)
	addSymlink("lib", "usr/lib", 0, 0)
	addFile("usr/lib/data.txt", []byte("libdata"), 0o644, 0, 0)
	addSymlink("etc/abs-link", "/usr/lib/data.txt", 999, 998)
	addSymlink("etc/dangling-link", "/does/not/exist", 0, 0)
	addSymlink("etc/long-link", "/opt/"+strings.Repeat("x", 120)+"/target", 0, 0)

	addFile("etc/resolv.conf", []byte("nameserver 10.0.2.3\n"), 0o644, 0, 0)
	addFile("etc/passwd", []byte("root:x:0:0:root:/root:/bin/nobash\n"), 0o644, 0, 0)
	addFile("etc/group", []byte("root:x:0:\n"), 0o644, 0, 0)
	addFile("etc/locked/readonly.conf", []byte("ro=1\n"), 0o440, 999, 998)
	addFile("etc/bigowner.txt", []byte("pax-uid-gid"), 0o600, 10_000_000, 10_000_001)
	addFile("usr/bin/suid.bin", []byte("suid"), 0o4755, 0, 0)

	// Case-sensitive siblings (impossible on case-insensitive APFS or Windows).
	addFile("usr/share/README", []byte("UPPER"), 0o644, 0, 0)
	addFile("usr/share/readme", []byte("lower"), 0o755, 1000, 1001)

	// Hard link pair (and a third link for testing overlay replacement of primary).
	addFile("usr/share/doc-a.txt", []byte("shared-inode"), 0o640, 42, 43)
	addHardlink("usr/share/doc-b.txt", "usr/share/doc-a.txt")
	addHardlink("usr/share/doc-c.txt", "usr/share/doc-a.txt")

	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return p
}

// TestExportAndRebuildTarRoundTripWithBurrow runs on Linux, macOS AND Windows
// without touching host permissions, links or case sensitivity. It verifies
// that exporting a Burrow image to tar and rebuilding unchanged preserves
// contents, exact POSIX modes, per-file UID/GID owners, symlinks, hard links,
// case-sensitive filenames, kernel manifest, and byte-identical disk digests.
func TestExportAndRebuildTarRoundTripWithBurrow(t *testing.T) {
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	if !burrowSupportsTar(tool) {
		t.Skip("burrow binary does not support export/--from-tar yet")
	}
	burrowRun := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}

	elfPath := writeELF(t, t.TempDir())
	elfBytes, err := os.ReadFile(elfPath)
	require.NoError(t, err)
	seedTar := writeSyntheticBaseTar(t, elfBytes)
	fixedTime := time.Unix(1_700_000_000, 0).UTC()

	// 1. Build initial image directly from seedTar using `burrow mkfs --from-tar`.
	origDisk := filepath.Join(t.TempDir(), "orig.img")
	cmd := exec.Command(tool,
		"mkfs", origDisk,
		"--from-tar", seedTar,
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
	require.NoError(t, err, "burrow mkfs --from-tar failed: %s", string(out))

	// 2. Export origDisk via ExportTemp.
	ex1, err := ExportTemp(context.Background(), burrowRun, origDisk)
	require.NoError(t, err)
	defer func() { require.NoError(t, ex1.Close()) }()

	require.Equal(t, "/usr/bin/app", ex1.KernelManifest.Program)
	require.Equal(t, []string{"--listen", ":8080"}, ex1.KernelManifest.Args)
	require.Equal(t, []string{"ALPHA=1", "HOME=/root", "ZED=a=b"}, ex1.KernelManifest.Env)
	require.Equal(t, "/srv/app", ex1.KernelManifest.Cwd)
	require.Equal(t, Process{User: "999:998", Cwd: "/srv/app", Fork: 32}, ex1.KernelManifest.Process())

	snap1, err := SnapshotTar(ex1.TarPath)
	require.NoError(t, err)
	byPath := map[string]TreeEntry{}
	for _, e := range snap1 {
		byPath[e.Path] = e
	}
	require.Equal(t, TreeDir, byPath["etc/locked"].Kind)
	require.Equal(t, uint16(0o555), byPath["etc/locked"].Mode)
	require.Equal(t, uint32(999), byPath["etc/locked"].UID)
	require.Equal(t, uint32(998), byPath["etc/locked"].GID)
	require.Equal(t, uint16(0o440), byPath["etc/locked/readonly.conf"].Mode)
	require.Equal(t, uint32(999), byPath["etc/locked/readonly.conf"].UID)
	require.Equal(t, uint32(10_000_000), byPath["etc/bigowner.txt"].UID)
	require.Equal(t, uint32(10_000_001), byPath["etc/bigowner.txt"].GID)
	require.Equal(t, uint16(0o4755), byPath["usr/bin/suid.bin"].Mode)
	require.Equal(t, TreeFile, byPath["usr/share/README"].Kind)
	require.Equal(t, TreeFile, byPath["usr/share/readme"].Kind)
	require.NotEqual(t, byPath["usr/share/README"].SHA256, byPath["usr/share/readme"].SHA256)
	require.Equal(t, TreeHardlink, byPath["usr/share/doc-b.txt"].Kind)
	require.Equal(t, "usr/share/doc-a.txt", byPath["usr/share/doc-b.txt"].LinkTarget)
	require.Equal(t, TreeSymlink, byPath["etc/long-link"].Kind)
	require.Equal(t, "/opt/"+strings.Repeat("x", 120)+"/target", byPath["etc/long-link"].LinkTarget)

	// 3. Rebuild unchanged via Builder.Build with BaseTar.
	env1, err := ex1.KernelManifest.EnvMap()
	require.NoError(t, err)
	store := makeStore(t)
	m2, err := NewBuilder(store).Build(context.Background(), BuildConfig{
		Name:        "tar-rebuilt",
		Tag:         "v1",
		BaseTar:     ex1.TarPath,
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
	ex2, err := ExportTemp(context.Background(), burrowRun, disk2)
	require.NoError(t, err)
	defer func() { require.NoError(t, ex2.Close()) }()

	snap2, err := SnapshotTar(ex2.TarPath)
	require.NoError(t, err)
	require.Equal(t, snap1, snap2, "rebuilt image must preserve every file, mode, owner, symlink, hardlink and case-sensitive name")
	require.Equal(t, ex1.KernelManifest, ex2.KernelManifest)

	// 4. Rebuild a second time from ex2 -> byte-identical disk digest.
	env2, err := ex2.KernelManifest.EnvMap()
	require.NoError(t, err)
	m3, err := NewBuilder(store).Build(context.Background(), BuildConfig{
		Name:        "tar-rebuilt",
		Tag:         "v2",
		BaseTar:     ex2.TarPath,
		ProgramPath: ex2.KernelManifest.Program,
		Args:        ex2.KernelManifest.Args,
		Env:         env2,
		Process:     ex2.KernelManifest.Process(),
		Created:     fixedTime,
		BurrowRun:   burrowRun,
	})
	require.NoError(t, err)
	require.Equal(t, m2.DiskDigest, m3.DiskDigest)

	// 5. Overlay onto BaseTar:
	//    - replace readonly file inside 0555 999:998 dir
	//    - place file through /lib -> usr/lib symlink
	//    - replace symlink /etc/abs-link without touching /usr/lib/data.txt
	//    - replace hard-link primary /usr/share/doc-a.txt while doc-b.txt & doc-c.txt
	//      keep the original "shared-inode" bytes and remain linked to each other
	//    - stage a template on /etc/locked/readonly.conf
	ovDir := t.TempDir()
	overRO := filepath.Join(ovDir, "ro.conf")
	require.NoError(t, os.WriteFile(overRO, []byte("port=${PORT}\n"), 0o644))
	overLib := filepath.Join(ovDir, "added.so")
	require.NoError(t, os.WriteFile(overLib, []byte("added"), 0o644))
	overLink := filepath.Join(ovDir, "abs.txt")
	require.NoError(t, os.WriteFile(overLink, []byte("regular-now"), 0o644))
	overHard := filepath.Join(ovDir, "doc-a.txt")
	require.NoError(t, os.WriteFile(overHard, []byte("replaced-a"), 0o644))
	port := "9090"

	m4, err := NewBuilder(store).Build(context.Background(), BuildConfig{
		Name:        "tar-rebuilt",
		Tag:         "overlay",
		BaseTar:     ex2.TarPath,
		ProgramPath: ex2.KernelManifest.Program,
		Args:        ex2.KernelManifest.Args,
		Env:         env2,
		Process:     ex2.KernelManifest.Process(),
		PkgFiles: []pkg.File{
			{HostPath: overRO, GuestPath: "etc/locked/readonly.conf"},
			{HostPath: overLib, GuestPath: "lib/added.so"},
			{HostPath: overLink, GuestPath: "etc/abs-link"},
			{HostPath: overHard, GuestPath: "usr/share/doc-a.txt"},
		},
		Templates: &imageconfig.Spec{
			Version: imageconfig.SpecVersion,
			Files:   []string{"/etc/locked/readonly.conf"},
			Vars:    map[string]imageconfig.Var{"PORT": {Default: &port}},
		},
		Created:   fixedTime,
		BurrowRun: burrowRun,
	})
	require.NoError(t, err)
	require.NotEqual(t, m2.DiskDigest, m4.DiskDigest)

	disk4, err := store.DiskPath(m4.Ref())
	require.NoError(t, err)
	ex4, err := ExportTemp(context.Background(), burrowRun, disk4)
	require.NoError(t, err)
	defer func() { require.NoError(t, ex4.Close()) }()

	idx4, err := IndexTar(ex4.TarPath)
	require.NoError(t, err)

	// /etc/locked kept 0555 and 999:998.
	require.Equal(t, int64(0o555), idx4.entries["etc/locked"].Mode&0o7777)
	require.Equal(t, 999, idx4.entries["etc/locked"].UID)
	require.Equal(t, 998, idx4.entries["etc/locked"].GID)

	// Template rendered with default PORT=9090 and symlinked cleanly.
	require.Equal(t, byte(tar.TypeSymlink), idx4.entries["etc/locked/readonly.conf"].Typeflag)
	rendered, err := idx4.ReadFile("/etc/locked/readonly.conf", 1024)
	require.NoError(t, err)
	require.Equal(t, "port=9090\n", string(rendered))

	// /lib/added.so landed inside usr/lib/added.so, keeping /lib as symlink.
	require.Equal(t, byte(tar.TypeSymlink), idx4.entries["lib"].Typeflag)
	gotAdded, err := idx4.ReadFile("/usr/lib/added.so", 1024)
	require.NoError(t, err)
	require.Equal(t, "added", string(gotAdded))

	// /etc/abs-link became a regular file; /usr/lib/data.txt was untouched.
	require.Equal(t, byte(tar.TypeReg), idx4.entries["etc/abs-link"].Typeflag)
	origData, err := idx4.ReadFile("/usr/lib/data.txt", 1024)
	require.NoError(t, err)
	require.Equal(t, "libdata", string(origData))

	// /usr/share/doc-a.txt has the new content; doc-b.txt was promoted with
	// original bytes and doc-c.txt remains linked to doc-b.txt!
	gotA, err := idx4.ReadFile("/usr/share/doc-a.txt", 1024)
	require.NoError(t, err)
	require.Equal(t, "replaced-a", string(gotA))

	gotB, err := idx4.ReadFile("/usr/share/doc-b.txt", 1024)
	require.NoError(t, err)
	require.Equal(t, "shared-inode", string(gotB))
	require.Equal(t, 42, idx4.entries["usr/share/doc-b.txt"].UID)
	require.Equal(t, 43, idx4.entries["usr/share/doc-b.txt"].GID)

	require.Equal(t, byte(tar.TypeLink), idx4.entries["usr/share/doc-c.txt"].Typeflag)
	require.Equal(t, "usr/share/doc-b.txt", idx4.entries["usr/share/doc-c.txt"].Linkname)
}

func TestBaseTar_ContentUUIDChangesOnOwner(t *testing.T) {
	makeTar := func(uid, gid int) string {
		p := filepath.Join(t.TempDir(), "b.tar")
		f, err := os.Create(p)
		require.NoError(t, err)
		tw := tar.NewWriter(f)
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: "file.txt", Typeflag: tar.TypeReg, Mode: 0o644, Uid: uid, Gid: gid, Size: 2, Format: tar.FormatPAX,
		}))
		_, err = tw.Write([]byte("ok"))
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		require.NoError(t, f.Close())
		return p
	}
	u1, err := ContentUUID(BuildConfig{Name: "a", BaseTar: makeTar(0, 0), ProgramPath: "/p"})
	require.NoError(t, err)
	u2, err := ContentUUID(BuildConfig{Name: "a", BaseTar: makeTar(999, 999), ProgramPath: "/p"})
	require.NoError(t, err)
	require.NotEqual(t, u1, u2)
}

// TestWriteMergedTar_HardlinkPromotionOrder is a hermetic test (no burrow
// required) verifying that when an overlay replaces a hard-link primary whose
// survivors are NOT in lexicographical order in the base tar (z-link appears
// before a-link), z-link is promoted to TypeReg and a-link points back to the
// earlier z-link entry, never forward to a later archive entry.
func TestWriteMergedTar_HardlinkPromotionOrder(t *testing.T) {
	baseTar := filepath.Join(t.TempDir(), "base.tar")
	f, err := os.Create(baseTar)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	stamp := time.Unix(1_700_000_000, 0).UTC()
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "orig.txt", Typeflag: tar.TypeReg, Mode: 0o640, Uid: 42, Gid: 43, Size: 5, ModTime: stamp, Format: tar.FormatPAX,
	}))
	_, err = tw.Write([]byte("hello"))
	require.NoError(t, err)
	// z-link intentionally precedes a-link in tar order!
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "z-link.txt", Typeflag: tar.TypeLink, Linkname: "orig.txt", Mode: 0o640, ModTime: stamp, Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "a-link.txt", Typeflag: tar.TypeLink, Linkname: "orig.txt", Mode: 0o640, ModTime: stamp, Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())

	baseIdx, err := IndexTar(baseTar)
	require.NoError(t, err)

	// Verify O(1) seek ReadFile works on both primary and hard link.
	gotOrig, err := baseIdx.ReadFile("/orig.txt", 1024)
	require.NoError(t, err)
	require.Equal(t, "hello", string(gotOrig))
	gotZ, err := baseIdx.ReadFile("/z-link.txt", 1024)
	require.NoError(t, err)
	require.Equal(t, "hello", string(gotZ))

	ovFile := filepath.Join(t.TempDir(), "new.txt")
	require.NoError(t, os.WriteFile(ovFile, []byte("new"), 0o644))

	mergedPath := filepath.Join(t.TempDir(), "merged.tar")
	mf, err := os.Create(mergedPath)
	require.NoError(t, err)
	_, err = writeMergedTar(
		mf,
		BuildConfig{BaseTar: baseTar, Created: stamp},
		baseIdx,
		[]tarOverlayItem{{guestPath: "orig.txt", hostPath: ovFile}},
		map[string]bool{"orig.txt": true},
		map[string]bool{"orig.txt": true},
		map[string]string{"z-link.txt": "orig.txt"},
		map[string]string{"a-link.txt": "z-link.txt"},
	)
	require.NoError(t, err)
	require.NoError(t, mf.Close())

	// Walk merged tar in archive order and verify z-link.txt (TypeReg) precedes
	// a-link.txt (TypeLink -> z-link.txt).
	rf, err := os.Open(mergedPath)
	require.NoError(t, err)
	defer func() { _ = rf.Close() }()
	tr := tar.NewReader(rf)
	seen := map[string]byte{}
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Name == "a-link.txt" {
			require.Equal(t, byte(tar.TypeLink), hdr.Typeflag)
			require.Equal(t, "z-link.txt", hdr.Linkname)
			require.Equal(t, byte(tar.TypeReg), seen["z-link.txt"], "hard link target must appear earlier in archive")
		}
		seen[hdr.Name] = hdr.Typeflag
	}
	require.Equal(t, byte(tar.TypeReg), seen["z-link.txt"])
	require.Equal(t, byte(tar.TypeReg), seen["orig.txt"])
}

func TestTarIndex_ReadFileChainedHardLinksAndErrors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "chain.tar")
	f, err := os.Create(p)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "real.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 7, Format: tar.FormatPAX,
	}))
	_, err = tw.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "link1.txt", Typeflag: tar.TypeLink, Linkname: "real.txt", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "link2.txt", Typeflag: tar.TypeLink, Linkname: "link1.txt", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "loop-a", Typeflag: tar.TypeLink, Linkname: "loop-b", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "loop-b", Typeflag: tar.TypeLink, Linkname: "loop-a", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())

	idx, err := IndexTar(p)
	require.NoError(t, err)

	got, err := idx.ReadFile("/link2.txt", 1024)
	require.NoError(t, err)
	require.Equal(t, "payload", string(got))

	_, err = idx.ReadFile("/loop-a", 1024)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too many hard link hops")

	// Simulate missing offset for a non-empty file -> must error, not return empty bytes.
	broken := idx.entries["real.txt"]
	broken.HasOffset = false
	idx.entries["real.txt"] = broken
	_, err = idx.ReadFile("/real.txt", 1024)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing data offset")
}

// TestSubtreeTar_OwnersPermsSymlinksAndHardlinks is a hermetic test (no burrow
// required) covering owners/modes, symlinks, inside hard links, outside hard
// links promoted in tar order (z-link before a-link), --src through a symlink,
// --src naming a file, missing --src, and partial destination cleanup on error.
func TestSubtreeTar_OwnersPermsSymlinksAndHardlinks(t *testing.T) {
	srcTar := filepath.Join(t.TempDir(), "src.tar")
	f, err := os.Create(srcTar)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	stamp := time.Unix(1_700_000_000, 0).UTC()

	writeDir := func(name string, mode int64, uid, gid int) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name + "/", Typeflag: tar.TypeDir, Mode: mode, Uid: uid, Gid: gid, ModTime: stamp, Format: tar.FormatPAX,
		}))
	}
	writeFile := func(name string, data []byte, mode int64, uid, gid int) {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeReg, Mode: mode, Uid: uid, Gid: gid, Size: int64(len(data)), ModTime: stamp, Format: tar.FormatPAX,
		}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}

	writeDir("etc", 0o755, 0, 0)
	writeFile("etc/outside.dat", []byte("outside-bytes"), 0o640, 77, 88)
	writeDir("var", 0o755, 0, 0)
	writeDir("var/data", 0o700, 999, 999)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "var/link-data", Typeflag: tar.TypeSymlink, Linkname: "data", Mode: 0o777, Format: tar.FormatPAX,
	}))
	writeFile("var/data/PG_VERSION", []byte("17\n"), 0o600, 999, 999)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "var/data/inside-hl", Typeflag: tar.TypeLink, Linkname: "var/data/PG_VERSION", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "var/data/sym", Typeflag: tar.TypeSymlink, Linkname: "PG_VERSION", Mode: 0o777, Uid: 999, Gid: 999, Format: tar.FormatPAX,
	}))
	// Two hard links inside var/data pointing to etc/outside.dat: z-out precedes a-out!
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "var/data/z-out", Typeflag: tar.TypeLink, Linkname: "etc/outside.dat", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "var/data/a-out", Typeflag: tar.TypeLink, Linkname: "etc/outside.dat", Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())

	// Extract via symlinked --src /var/link-data -> /var/data.
	dstTar := filepath.Join(t.TempDir(), "sub.tar")
	n, err := SubtreeTar(srcTar, "/var/link-data", dstTar)
	require.NoError(t, err)
	require.Equal(t, int64(5), n)

	// Verify tar order & fields: ./ root preserves var/data mode/uid/gid, and
	// z-out is promoted as TypeReg BEFORE a-out (TypeLink -> z-out).
	rf, err := os.Open(dstTar)
	require.NoError(t, err)
	defer func() { _ = rf.Close() }()
	tr := tar.NewReader(rf)
	seen := map[string]byte{}
	var rootHdr *tar.Header
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Name == "./" {
			cp := *hdr
			rootHdr = &cp
		}
		if hdr.Name == "a-out" {
			require.Equal(t, byte(tar.TypeLink), hdr.Typeflag)
			require.Equal(t, "z-out", hdr.Linkname)
			require.Equal(t, byte(tar.TypeReg), seen["z-out"], "promoted hard link must precede repointed sibling")
		}
		seen[hdr.Name] = hdr.Typeflag
	}
	require.NotNil(t, rootHdr, "subtree root header ./ must be preserved")
	require.Equal(t, byte(tar.TypeDir), rootHdr.Typeflag)
	require.Equal(t, int64(0o700), rootHdr.Mode&0o7777)
	require.Equal(t, 999, rootHdr.Uid)
	require.Equal(t, 999, rootHdr.Gid)

	idx, err := IndexTar(dstTar)
	require.NoError(t, err)
	require.Equal(t, 999, idx.entries["PG_VERSION"].UID)
	require.Equal(t, 999, idx.entries["PG_VERSION"].GID)
	require.Equal(t, int64(0o600), idx.entries["PG_VERSION"].Mode&0o7777)
	require.Equal(t, byte(tar.TypeLink), idx.entries["inside-hl"].Typeflag)
	require.Equal(t, "PG_VERSION", idx.entries["inside-hl"].Linkname)
	require.Equal(t, byte(tar.TypeSymlink), idx.entries["sym"].Typeflag)
	require.Equal(t, "PG_VERSION", idx.entries["sym"].Linkname)

	gotOut, err := idx.ReadFile("/z-out", 1024)
	require.NoError(t, err)
	require.Equal(t, "outside-bytes", string(gotOut))
	require.Equal(t, 77, idx.entries["z-out"].UID)
	require.Equal(t, 88, idx.entries["z-out"].GID)
	gotOut2, err := idx.ReadFile("/a-out", 1024)
	require.NoError(t, err)
	require.Equal(t, "outside-bytes", string(gotOut2))

	// Error cases must not leave dstTar behind.
	badFileDst := filepath.Join(t.TempDir(), "file.tar")
	_, err = SubtreeTar(srcTar, "/var/data/PG_VERSION", badFileDst)
	require.ErrorIs(t, err, ErrSubtreeNotDir)
	_, statErr := os.Stat(badFileDst)
	require.True(t, os.IsNotExist(statErr))

	missingDst := filepath.Join(t.TempDir(), "missing.tar")
	_, err = SubtreeTar(srcTar, "/does/not/exist", missingDst)
	require.ErrorIs(t, err, ErrSubtreeNotFound)
	_, statErr = os.Stat(missingDst)
	require.True(t, os.IsNotExist(statErr))

	// Outside hardlink targeting a non-regular entry (symlink) must fail cleanly.
	badHLTar := filepath.Join(t.TempDir(), "badhl.tar")
	bf, err := os.Create(badHLTar)
	require.NoError(t, err)
	btw := tar.NewWriter(bf)
	require.NoError(t, btw.WriteHeader(&tar.Header{
		Name: "etc/sym", Typeflag: tar.TypeSymlink, Linkname: "/target", Format: tar.FormatPAX,
	}))
	require.NoError(t, btw.WriteHeader(&tar.Header{
		Name: "sub/", Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatPAX,
	}))
	require.NoError(t, btw.WriteHeader(&tar.Header{
		Name: "sub/bad", Typeflag: tar.TypeLink, Linkname: "etc/sym", Format: tar.FormatPAX,
	}))
	require.NoError(t, btw.Close())
	require.NoError(t, bf.Close())

	badHLDst := filepath.Join(t.TempDir(), "badhl-out.tar")
	_, err = SubtreeTar(badHLTar, "/sub", badHLDst)
	require.ErrorContains(t, err, "not a regular file")
	_, statErr = os.Stat(badHLDst)
	require.True(t, os.IsNotExist(statErr))
}

func TestSubtreeTar_HardlinkBeforeOutsideTarget(t *testing.T) {
	srcTar := filepath.Join(t.TempDir(), "reverse.tar")
	f, err := os.Create(srcTar)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	// Hardlink inside /sub appears BEFORE its outside target /shared/data.bin.
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "sub/", Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatPAX,
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "sub/link.bin", Typeflag: tar.TypeLink, Linkname: "shared/data.bin", Format: tar.FormatPAX,
	}))
	payload := []byte("target-appears-later")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "shared/data.bin", Typeflag: tar.TypeReg, Mode: 0o640, Uid: 999, Gid: 998, Size: int64(len(payload)), Format: tar.FormatPAX,
	}))
	_, err = tw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())

	dstTar := filepath.Join(t.TempDir(), "out.tar")
	n, err := SubtreeTar(srcTar, "/sub", dstTar)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	of, err := os.Open(dstTar)
	require.NoError(t, err)
	defer func() { _ = of.Close() }()
	tr := tar.NewReader(of)
	var gotData []byte
	var gotMode int64
	var gotUID, gotGID int
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if hdr.Name == "link.bin" {
			require.Equal(t, byte(tar.TypeReg), hdr.Typeflag)
			gotMode = hdr.Mode
			gotUID = hdr.Uid
			gotGID = hdr.Gid
			gotData, err = io.ReadAll(tr)
			require.NoError(t, err)
		}
	}
	require.Equal(t, payload, gotData)
	require.Equal(t, int64(0o640), gotMode)
	require.Equal(t, 999, gotUID)
	require.Equal(t, 998, gotGID)
}

func TestBuildBurrowFromTarHonorsPkgFileMode(t *testing.T) {
	dir := t.TempDir()
	baseTar := filepath.Join(dir, "base.tar")
	bf, err := os.Create(baseTar)
	require.NoError(t, err)
	btw := tar.NewWriter(bf)
	require.NoError(t, btw.WriteHeader(&tar.Header{
		Name: "program", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3, Format: tar.FormatPAX,
	}))
	_, err = btw.Write([]byte("old"))
	require.NoError(t, err)
	require.NoError(t, btw.Close())
	require.NoError(t, bf.Close())

	// Simulate Windows NTFS: host file on disk has 0644, while pkg.File.Mode
	// carries the 0755 mode sent in the build context tar.
	newProg := filepath.Join(dir, "new-prog")
	require.NoError(t, os.WriteFile(newProg, []byte("new-elf"), 0o644)) //nolint:gosec // test fixture simulates non-executable NTFS mode

	var gotMode int64
	var gotBody []byte
	fakeBurrow := func(ctx context.Context, args ...string) *exec.Cmd {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--from-tar" {
				f, openErr := os.Open(args[i+1])
				require.NoError(t, openErr)
				tr := tar.NewReader(f)
				for {
					hdr, nextErr := tr.Next()
					if errors.Is(nextErr, io.EOF) {
						break
					}
					require.NoError(t, nextErr)
					if hdr.Name == "program" {
						gotMode = hdr.Mode
						gotBody, nextErr = io.ReadAll(tr)
						require.NoError(t, nextErr)
					}
				}
				require.NoError(t, f.Close())
			}
		}
		if runtime.GOOS == "windows" {
			return exec.CommandContext(ctx, "cmd", "/c", "exit", "0")
		}
		return exec.CommandContext(ctx, "true")
	}

	err = buildBurrowFromTar(context.Background(), BuildConfig{
		BaseTar:     baseTar,
		ProgramPath: "/program",
		PkgFiles:    []pkg.File{{HostPath: newProg, GuestPath: "program", Mode: 0o755}},
		BurrowRun:   fakeBurrow,
	}, filepath.Join(dir, "out.img"), 1<<20)
	require.NoError(t, err)
	require.Equal(t, []byte("new-elf"), gotBody)
	require.Equal(t, int64(0o755), gotMode)
}
