package pkg

import (
	"archive/tar"
	"debug/elf"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestELFClosureIncludesGlibcRuntimeHelpers(t *testing.T) {
	for _, tc := range []struct {
		arch    string
		machine elf.Machine
	}{{"aarch64", elf.EM_AARCH64}, {"x86_64", elf.EM_X86_64}} {
		t.Run(tc.arch, func(t *testing.T) {
			libdir := "lib/" + tc.arch + "-linux-gnu/"
			contents := map[string]string{
				"bin/app":                  string(syntheticELF(tc.machine, "", []string{"libc.so.6"}, "")),
				libdir + "libc.so.6":       string(syntheticELF(tc.machine, "", nil, "")),
				libdir + "libgcc_s.so.1":   string(syntheticELF(tc.machine, "", []string{"libc.so.6"}, "")),
				libdir + "libnss_dns.so.2": string(syntheticELF(tc.machine, "", nil, "")),
			}
			var entries []tar.Header
			for name := range contents {
				entries = append(entries, tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644})
			}
			cfs := newContainerFS(t, writeSyntheticTar(t, entries, contents))
			got, err := cfs.elfClosure("/bin/app")
			require.NoError(t, err)
			require.Len(t, got, 4, "circular dependency must not duplicate libc")
			require.Contains(t, got, "/"+libdir+"libgcc_s.so.1")
			require.Contains(t, got, "/"+libdir+"libnss_dns.so.2")
		})
	}
}

// syntheticTarFS indexes contents (guest path -> data) as a container filesystem.
func syntheticTarFS(t *testing.T, contents map[string]string) *containerFS {
	t.Helper()
	var entries []tar.Header
	for name := range contents {
		entries = append(entries, tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755})
	}
	return newContainerFS(t, writeSyntheticTar(t, entries, contents))
}

// TestELFClosureIgnoresInterpreterOfSharedLibrary has the shape of the ops
// packages built on Arch (eyberg/envoy, python, bun): the program asks for
// /lib64/ld-linux-x86-64.so.2, which the package ships, and its libc.so.6
// carries a PT_INTERP of /usr/lib/ld-linux-x86-64.so.2, which it does not.
// The loader reads PT_INTERP from the executable only.
func TestELFClosureIgnoresInterpreterOfSharedLibrary(t *testing.T) {
	cfs := syntheticTarFS(t, map[string]string{
		"envoy":                      string(syntheticELF(elf.EM_X86_64, "/lib64/ld-linux-x86-64.so.2", []string{"libc.so.6"}, "")),
		"lib64/ld-linux-x86-64.so.2": string(syntheticELF(elf.EM_X86_64, "", nil, "")),
		"usr/lib/libc.so.6":          string(syntheticELF(elf.EM_X86_64, "/usr/lib/ld-linux-x86-64.so.2", []string{"ld-linux-x86-64.so.2"}, "")),
	})
	got, err := cfs.elfClosure("/envoy")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"/envoy", "/lib64/ld-linux-x86-64.so.2", "/usr/lib/libc.so.6"}, got)

	// The program's own interpreter is still required.
	cfs = syntheticTarFS(t, map[string]string{
		"envoy":             string(syntheticELF(elf.EM_X86_64, "/lib64/ld-linux-x86-64.so.2", []string{"libc.so.6"}, "")),
		"usr/lib/libc.so.6": string(syntheticELF(elf.EM_X86_64, "", nil, "")),
	})
	_, err = cfs.elfClosure("/envoy")
	require.ErrorContains(t, err, "ld-linux-x86-64.so.2")
}

// TestELFClosureSkipsHelperWithMissingDependency has the shape of
// eyberg/haproxy, perl and the JVM packages: libnss_dns.so.2 is shipped, the
// libresolv.so.2 it needs is not. glibc loads it with dlopen and copes when it
// cannot, so the build goes on without it; a DT_NEEDED of the program that is
// missing still fails.
func TestELFClosureSkipsHelperWithMissingDependency(t *testing.T) {
	const lib = "lib/x86_64-linux-gnu/"
	contents := map[string]string{
		"haproxy":                 "",
		lib + "libc.so.6":         string(syntheticELF(elf.EM_X86_64, "", nil, "")),
		lib + "libnss_dns.so.2":   string(syntheticELF(elf.EM_X86_64, "", []string{"libresolv.so.2", "libc.so.6"}, "")),
		lib + "libnss_files.so.2": string(syntheticELF(elf.EM_X86_64, "", []string{"libc.so.6"}, "")),
	}
	contents["haproxy"] = string(syntheticELF(elf.EM_X86_64, "", []string{"libc.so.6"}, ""))
	got, err := syntheticTarFS(t, contents).elfClosure("/haproxy")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"/haproxy", "/" + lib + "libc.so.6", "/" + lib + "libnss_files.so.2"}, got)

	contents[lib+"libresolv.so.2"] = string(syntheticELF(elf.EM_X86_64, "", nil, ""))
	got, err = syntheticTarFS(t, contents).elfClosure("/haproxy")
	require.NoError(t, err)
	require.Contains(t, got, "/"+lib+"libnss_dns.so.2")
	require.Contains(t, got, "/"+lib+"libresolv.so.2")

	// A helper that is there but broken is not left out: an arm64
	// libnss_dns.so.2 in an x86_64 package fails the build as before.
	contents[lib+"libnss_dns.so.2"] = string(syntheticELF(elf.EM_AARCH64, "", nil, ""))
	_, err = syntheticTarFS(t, contents).elfClosure("/haproxy")
	require.ErrorContains(t, err, "mixed architectures")
	contents[lib+"libnss_dns.so.2"] = string(syntheticELF(elf.EM_X86_64, "", nil, ""))

	contents["haproxy"] = string(syntheticELF(elf.EM_X86_64, "", []string{"libc.so.6", "libpcre.so.3"}, ""))
	_, err = syntheticTarFS(t, contents).elfClosure("/haproxy")
	require.ErrorContains(t, err, "missing dependency libpcre.so.3")
}

// TestELFClosureMatchesLoadedSoname has the shape of eyberg/knotd: the
// program names its libraries by path (DT_NEEDED "./libknot.so.15",
// "./libdnssec.so.9") and libknot.so.15 asks for plain "libdnssec.so.9",
// which no search directory holds. glibc satisfies it with the
// libdnssec.so.9 the program already loaded, whose DT_SONAME matches.
func TestELFClosureMatchesLoadedSoname(t *testing.T) {
	contents := map[string]string{
		"knotd":          string(syntheticELF(elf.EM_X86_64, "", []string{"./libknot.so.15", "./libdnssec.so.9"}, "")),
		"libknot.so.15":  string(syntheticSharedELF(elf.EM_X86_64, "", []string{"libdnssec.so.9"}, "/home/eyberg/kn/knot-dns/src/.libs", "libknot.so.15")),
		"libdnssec.so.9": string(syntheticSharedELF(elf.EM_X86_64, "", nil, "", "libdnssec.so.9")),
	}
	got, err := syntheticTarFS(t, contents).elfClosure("/knotd")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"/knotd", "/libknot.so.15", "/libdnssec.so.9"}, got)

	// Only a DT_SONAME counts: a file of that name the program loaded
	// under a soname of its own does not answer for it.
	contents["libdnssec.so.9"] = string(syntheticSharedELF(elf.EM_X86_64, "", nil, "", "libdnssec.so.8"))
	_, err = syntheticTarFS(t, contents).elfClosure("/knotd")
	require.ErrorContains(t, err, "/libknot.so.15: missing dependency libdnssec.so.9")

	// Nor does an object outside the closure.
	contents["knotd"] = string(syntheticELF(elf.EM_X86_64, "", []string{"./libknot.so.15"}, ""))
	contents["libdnssec.so.9"] = string(syntheticSharedELF(elf.EM_X86_64, "", nil, "", "libdnssec.so.9"))
	_, err = syntheticTarFS(t, contents).elfClosure("/knotd")
	require.ErrorContains(t, err, "/libknot.so.15: missing dependency libdnssec.so.9")
}

// writeSyntheticTar builds a tar file describing a container filesystem, without
// creating any real files or symlinks on the host. Regular-file sizes are filled
// in from contents so the archive is well formed.
func writeSyntheticTar(t *testing.T, entries []tar.Header, contents map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "export.tar")
	f, err := os.Create(p)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	for _, h := range entries {
		hdr := h
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(contents[hdr.Name]))
		}
		require.NoError(t, tw.WriteHeader(&hdr))
		if hdr.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(contents[hdr.Name]))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return p
}

func newContainerFS(t *testing.T, tarPath string) *containerFS {
	t.Helper()
	idx, err := indexTar(tarPath)
	require.NoError(t, err)
	return &containerFS{tarPath: tarPath, index: idx}
}

// TestContainerFS_ResolveAndRead is the core F-030 mechanism: reading files out
// of an exported container filesystem, following symlinks logically, with no
// shell/coreutils in the image and no symlinks created on the host.
func TestContainerFS_ResolveAndRead(t *testing.T) {
	tarPath := writeSyntheticTar(t, []tar.Header{
		// tar entry names have no leading slash, matching `docker export`.
		{Name: "usr/local/bin/redis-server", Typeflag: tar.TypeReg, Mode: 0o755},
		// Relative symlink: libc.so.6 -> libc-2.31.so in the same dir.
		{Name: "lib/x86_64-linux-gnu/libc.so.6", Typeflag: tar.TypeSymlink, Linkname: "libc-2.31.so"},
		{Name: "lib/x86_64-linux-gnu/libc-2.31.so", Typeflag: tar.TypeReg, Mode: 0o644},
		// Absolute symlink: /lib64 -> /usr/lib64, then the loader lives under it.
		{Name: "lib64", Typeflag: tar.TypeSymlink, Linkname: "/usr/lib64"},
		{Name: "usr/lib64/ld-linux-x86-64.so.2", Typeflag: tar.TypeReg, Mode: 0o755},
	}, map[string]string{
		"usr/local/bin/redis-server":        "REDIS",
		"lib/x86_64-linux-gnu/libc-2.31.so": "LIBC",
		"usr/lib64/ld-linux-x86-64.so.2":    "LOADER",
	})
	cfs := newContainerFS(t, tarPath)

	// Plain file.
	real, err := cfs.resolve("/usr/local/bin/redis-server")
	require.NoError(t, err)
	require.Equal(t, "/usr/local/bin/redis-server", real)

	// Relative symlink is followed to the real file.
	real, err = cfs.resolve("/lib/x86_64-linux-gnu/libc.so.6")
	require.NoError(t, err)
	require.Equal(t, "/lib/x86_64-linux-gnu/libc-2.31.so", real)
	data, err := cfs.readFile(real)
	require.NoError(t, err)
	require.Equal(t, "LIBC", string(data))

	// Absolute directory-symlink component is followed: /lib64/ld... -> /usr/lib64/ld...
	real, err = cfs.resolve("/lib64/ld-linux-x86-64.so.2")
	require.NoError(t, err)
	require.Equal(t, "/usr/lib64/ld-linux-x86-64.so.2", real)

	// Missing path errors rather than silently returning something.
	_, err = cfs.resolve("/no/such/file")
	require.Error(t, err)
}

func TestContainerFS_ResolveRejectsSymlinkCycle(t *testing.T) {
	tarPath := writeSyntheticTar(t, []tar.Header{
		{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "/b"},
		{Name: "b", Typeflag: tar.TypeSymlink, Linkname: "/a"},
	}, nil)
	cfs := newContainerFS(t, tarPath)
	_, err := cfs.resolve("/a")
	require.Error(t, err)
	require.Contains(t, err.Error(), "symlink hops")
}

// TestElfClosure_NonELF confirms a non-ELF target (e.g. a shell script) yields
// an error: importing a shell launcher cannot produce a runnable package.
func TestElfClosure_NonELF(t *testing.T) {
	tarPath := writeSyntheticTar(t, []tar.Header{
		{Name: "entry.sh", Typeflag: tar.TypeReg, Mode: 0o755},
	}, map[string]string{"entry.sh": "#!/bin/sh\necho hi\n"})
	cfs := newContainerFS(t, tarPath)

	closure, err := cfs.elfClosure("/entry.sh")
	require.Error(t, err)
	require.Nil(t, closure)
}

// TestTarEntryName_NormalizesAndNeutralizesTraversal locks in that guest paths
// are rooted, slash-cleaned, and can never escape the extraction root via "..".
func TestTarEntryName_NormalizesAndNeutralizesTraversal(t *testing.T) {
	cases := map[string]string{
		"/lib64/ld-linux-x86-64.so.2": "lib64/ld-linux-x86-64.so.2",
		"lib64/ld-linux-x86-64.so.2":  "lib64/ld-linux-x86-64.so.2",
		"usr/local/bin/redis-server":  "usr/local/bin/redis-server",
		"libc.so.6":                   "libc.so.6",
		"../../etc/passwd":            "etc/passwd", // ".." neutralized
		"/a/../b/c":                   "b/c",
		"./x":                         "x",
	}
	for in, want := range cases {
		require.Equalf(t, want, tarEntryName(in), "tarEntryName(%q)", in)
	}
	require.Empty(t, tarEntryName("/"))
	require.Empty(t, tarEntryName("."))
}

// TestCreateFromFiles_PreservesGuestPaths is the direct F-024 regression: a
// package built from files at absolute image paths must round-trip through the
// archive and come back with those paths intact — NOT flattened to basenames,
// which is what made from-docker images fail preflight ("interpreter … is not in
// the image"). It exercises CreateFromFiles -> Extract -> ExtractedFileList.
func TestCreateFromFiles_PreservesGuestPaths(t *testing.T) {
	src := t.TempDir()
	mkfile := func(name, content string) string {
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o755))
		return p
	}
	files := []File{
		{HostPath: mkfile("redis-server", "BIN"), GuestPath: "usr/local/bin/redis-server"},
		{HostPath: mkfile("ld.so", "LD"), GuestPath: "lib64/ld-linux-x86-64.so.2"},
		{HostPath: mkfile("libc", "LIBC"), GuestPath: "lib/x86_64-linux-gnu/libc.so.6"},
	}

	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, store.CreateFromFiles("redis", "7.2", files, "redis from docker", "redis"))
	require.NoError(t, store.Extract(Package{Name: "redis", Version: "7.2"}))

	got, err := store.ExtractedFileList("redis", "7.2")
	require.NoError(t, err)

	guest := make(map[string]string, len(got))
	for _, f := range got {
		data, rerr := os.ReadFile(f.HostPath)
		require.NoError(t, rerr)
		guest[f.GuestPath] = string(data)
	}
	require.Equal(t, "BIN", guest["usr/local/bin/redis-server"])
	require.Equal(t, "LD", guest["lib64/ld-linux-x86-64.so.2"])
	require.Equal(t, "LIBC", guest["lib/x86_64-linux-gnu/libc.so.6"])
	// The interpreter must live at the exact path a dynamic ELF references, so it
	// is NOT flattened to the image root.
	require.NotContains(t, guest, "ld-linux-x86-64.so.2")
	require.NotContains(t, guest, "redis-server")
}

// TestCreate_FlatLayoutBackwardCompatible confirms the legacy basename-rooted
// Create path is unchanged: a flat archive still yields basename guest paths.
func TestCreate_FlatLayoutBackwardCompatible(t *testing.T) {
	src := t.TempDir()
	bin := filepath.Join(src, "myapp")
	require.NoError(t, os.WriteFile(bin, []byte("BIN"), 0o755))
	lib := filepath.Join(src, "libextra.so")
	require.NoError(t, os.WriteFile(lib, []byte("LIB"), 0o755))

	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, store.Create("myapp", "1.0.0", bin, []string{lib}, "", ""))
	require.NoError(t, store.Extract(Package{Name: "myapp", Version: "1.0.0"}))

	got, err := store.ExtractedFileList("myapp", "1.0.0")
	require.NoError(t, err)
	guest := map[string]bool{}
	for _, f := range got {
		guest[f.GuestPath] = true
	}
	require.True(t, guest["myapp"])
	require.True(t, guest["libextra.so"])
}

// TestExtractedFileList_KeepsEmptyDirectories: a package that maps an empty
// directory (PostgreSQL's pg_notify in a data directory made at build time)
// must bring it into the image. The store used to list only regular files,
// so the directory was in the archive but not in the image, and postgres
// stopped at start with "could not open directory "pg_notify"".
func TestExtractedFileList_KeepsEmptyDirectories(t *testing.T) {
	src := t.TempDir()
	conf := filepath.Join(src, "postgresql.conf")
	require.NoError(t, os.WriteFile(conf, []byte("CONF"), 0o644))
	files := []File{
		{HostPath: conf, GuestPath: "var/lib/postgresql/data/pgdata/postgresql.conf"},
		{GuestPath: "var/lib/postgresql/data/pgdata/pg_notify", IsDir: true},
	}

	store, err := NewStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, store.CreateFromFiles("postgresql", "18.7", files, "postgresql", "postgresql"))
	require.NoError(t, store.Extract(Package{Name: "postgresql", Version: "18.7"}))

	got, err := store.ExtractedFileList("postgresql", "18.7")
	require.NoError(t, err)
	dirs := map[string]bool{}
	regular := map[string]bool{}
	for _, f := range got {
		if f.IsDir {
			require.Empty(t, f.HostPath, "an empty directory has no host file")
			dirs[f.GuestPath] = true
		} else {
			regular[f.GuestPath] = true
		}
	}
	require.True(t, dirs["var/lib/postgresql/data/pgdata/pg_notify"], "the empty directory is listed: %v", got)
	require.True(t, regular["var/lib/postgresql/data/pgdata/postgresql.conf"])
	// A directory with entries comes with them, not as an entry of its own.
	require.False(t, dirs["var/lib/postgresql/data/pgdata"])
	require.Len(t, got, 2)
}
