package pkg

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func opsDir(name string) tarEntry {
	return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}}
}

func opsExec(name, body string) tarEntry {
	e := regular(name, body)
	e.hdr.Mode = 0o755
	return e
}

// writeOpsArchive places archive as the downloaded package so Extract can run
// without the network.
func writeOpsArchive(t *testing.T, store *OpsStore, archive []byte) string {
	t.Helper()
	dir := store.PackageDir("radiosilence", "nano-web", "0.1.7")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, store.arch+".tar.gz"), archive, 0o644))
	return dir
}

// Ops packages are published with one top-level directory, but tar writers
// list it differently. The review of 0.1.0 found nano-web 0.1.7/0.1.8, bob
// 0.0.2, axonet-router v0.1 and bun 1.3.5 (arm64) whose root entry is
// "nano-web_0.1.7" with no trailing slash: the root was not stripped, so the
// build saw neither package.manifest nor sysroot/.
func TestOpsStore_Extract_FlattensEveryRootSpelling(t *testing.T) {
	const manifest = `{"Program":"nano-web_0.1.7/nano-web","Version":"0.1.7"}`
	withRoot := func(root string, rootEntry ...tarEntry) []tarEntry {
		return append(rootEntry,
			regular(root+"package.manifest", manifest),
			opsExec(root+"nano-web", "elf"),
			opsDir(root+"sysroot/"),
			regular(root+"sysroot/lib/libc.so.6", "libc"),
		)
	}
	cases := map[string][]tarEntry{
		"root with slash":         withRoot("nano-web_0.1.7/", opsDir("nano-web_0.1.7/")),
		"root without slash":      withRoot("nano-web_0.1.7/", opsDir("nano-web_0.1.7")),
		"root without dir entry":  withRoot("nano-web_0.1.7/"),
		"root under dot":          withRoot("./nano-web_0.1.7/", opsDir("./"), opsDir("./nano-web_0.1.7")),
		"no root, sysroot listed": withRoot("", opsDir("sysroot/")),
		"no root, file first":     withRoot(""),
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			store, err := NewOpsStore(t.TempDir())
			require.NoError(t, err)
			dir := writeOpsArchive(t, store, tarGz(t, entries...))

			require.NoError(t, store.Extract("radiosilence", "nano-web", "0.1.7"))

			cfg, err := store.LoadPackageManifest("radiosilence", "nano-web", "0.1.7")
			require.NoError(t, err, "package.manifest must sit at the package top")
			require.Equal(t, "nano-web_0.1.7/nano-web", cfg.Program)
			require.FileExists(t, filepath.Join(dir, "nano-web"))
			require.FileExists(t, filepath.Join(dir, "sysroot", "lib", "libc.so.6"))
			require.True(t, store.IsExtracted("radiosilence", "nano-web", "0.1.7"))
		})
	}
}

// A package extracted by 0.1.0 from such an archive is on disk one level too
// deep. It must not count as extracted, and re-extracting must leave only the
// flattened tree: the stale copy would otherwise be packed into the image.
func TestOpsStore_Extract_ReplacesUnflattenedTree(t *testing.T) {
	store, err := NewOpsStore(t.TempDir())
	require.NoError(t, err)
	dir := writeOpsArchive(t, store, tarGz(t,
		opsDir("nano-web_0.1.7"),
		regular("nano-web_0.1.7/package.manifest", `{"Program":"nano-web_0.1.7/nano-web"}`),
		opsExec("nano-web_0.1.7/nano-web", "elf"),
	))
	stale := filepath.Join(dir, "nano-web_0.1.7")
	writePkgFile(t, stale, "package.manifest", `{"Program":"nano-web_0.1.7/nano-web"}`)
	writePkgFile(t, stale, "nano-web", "elf")

	require.False(t, store.IsExtracted("radiosilence", "nano-web", "0.1.7"))
	require.NoError(t, store.Extract("radiosilence", "nano-web", "0.1.7"))

	require.NoDirExists(t, stale)
	require.FileExists(t, filepath.Join(dir, "package.manifest"))
	require.True(t, store.IsExtracted("radiosilence", "nano-web", "0.1.7"))
}

// The ops index spells amd64 as "x86_64" or leaves it empty on old entries.
func TestOpsPackageList_SearchArch(t *testing.T) {
	list := &OpsPackageList{Packages: []OpsPackage{
		{Namespace: "eyberg", Name: "node", Version: "v18.17.0", Arch: "arm64"},
		{Namespace: "eyberg", Name: "node", Version: "v16.5.0", Arch: "x86_64"},
		{Namespace: "eyberg", Name: "node", Version: "v14.0.0"},
		{Namespace: "eyberg", Name: "python", Version: "3.10.6", Arch: "arm64"},
	}}
	versions := func(ps []OpsPackage) []string {
		var v []string
		for _, p := range ps {
			v = append(v, p.Version)
		}
		return v
	}
	require.Equal(t, []string{"v18.17.0"}, versions(list.SearchArch("node", "arm64")))
	require.Equal(t, []string{"v16.5.0", "v14.0.0"}, versions(list.SearchArch("node", "amd64")))
	require.Empty(t, list.SearchArch("node", "riscv64"))
}
