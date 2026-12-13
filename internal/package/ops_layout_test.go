package pkg

import (
	"archive/tar"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeOpsArchiveAt places archive as the downloaded package ns/name:version.
func writeOpsArchiveAt(t *testing.T, store *OpsStore, ns, name, version string, archive []byte) {
	t.Helper()
	dir := store.PackageDir(ns, name, version)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, store.arch+".tar.gz"), archive, 0o644))
}

// imageFiles extracts the package and returns what goes into the image, by
// guest path, the way a build gets it (VerifiedFiles). Directories are listed
// with a trailing slash.
func imageFiles(t *testing.T, store *OpsStore, ns, name, version string) map[string]File {
	t.Helper()
	require.NoError(t, store.Extract(ns, name, version))
	files, _, err := store.VerifiedFiles(ns, name, version, "linux/amd64", "")
	require.NoError(t, err)
	out := make(map[string]File, len(files))
	for _, f := range files {
		key := f.GuestPath
		if f.IsDir {
			key += "/"
		}
		_, dup := out[key]
		require.False(t, dup, "guest path %s listed twice", key)
		out[key] = f
	}
	return out
}

func sortedGuestPaths(files map[string]File) []string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// The review of 2026-12-12 found seven eyberg packages (tomcat, drupal,
// gatsby, roundcube, vtiger, coroot, coldframe) refused with "different
// content collides at /README.md" (or /db.sqlite, /HEAD): jerboa put every
// file outside sysroot/ at /<basename>, where it met a sysroot file of the
// same name. ops (lepton BuildPackageManifest) copies only sysroot/ and the
// program named by package.manifest. These archives keep the shape of the
// published ones.
func TestOpsStore_ImageFiles_OnlySysrootAndProgram(t *testing.T) {
	t.Run("tomcat: absolute Program, README.md beside sysroot", func(t *testing.T) {
		store, err := NewOpsStore(t.TempDir())
		require.NoError(t, err)
		writeOpsArchiveAt(t, store, "eyberg", "tomcat", "9.0.19", tarGz(t,
			opsDir("tomcat_9.0.19/"),
			regular("tomcat_9.0.19/package.manifest", `{"Program":"/usr/lib/jvm/java-8-openjdk-amd64/jre/bin/java","Version":"9.0.19","Args":["java","org.apache.catalina.startup.Bootstrap","start"]}`),
			regular("tomcat_9.0.19/README.md", "ops package readme"),
			opsDir("tomcat_9.0.19/sysroot/"),
			regular("tomcat_9.0.19/sysroot/README.md", "tomcat distribution readme"),
			opsExec("tomcat_9.0.19/sysroot/usr/lib/jvm/java-8-openjdk-amd64/jre/bin/java", "java"),
			regular("tomcat_9.0.19/sysroot/conf/server.xml", "<Server/>"),
		))
		files := imageFiles(t, store, "eyberg", "tomcat", "9.0.19")
		require.Equal(t, []string{
			"README.md",
			"conf/server.xml",
			"usr/lib/jvm/java-8-openjdk-amd64/jre/bin/java",
		}, sortedGuestPaths(files))
		readme, err := os.ReadFile(files["README.md"].HostPath)
		require.NoError(t, err)
		require.Equal(t, "tomcat distribution readme", string(readme), "/README.md is the sysroot file, as ops builds it")
	})

	t.Run("coroot: relative Program, data tree with two db.sqlite", func(t *testing.T) {
		store, err := NewOpsStore(t.TempDir())
		require.NoError(t, err)
		writeOpsArchiveAt(t, store, "eyberg", "coroot", "1.0.0", tarGz(t,
			opsDir("coroot_1.0.0/"),
			opsExec("coroot_1.0.0/coroot", "elf"),
			opsDir("coroot_1.0.0/data/"),
			regular("coroot_1.0.0/data/instance.uuid", "uuid"),
			regular("coroot_1.0.0/data/db.sqlite", "main db"),
			opsDir("coroot_1.0.0/data/cache/"),
			regular("coroot_1.0.0/data/cache/db.sqlite", "cache db"),
			regular("coroot_1.0.0/README.md", "readme"),
			regular("coroot_1.0.0/package.manifest", `{"Program":"coroot_1.0.0/coroot","Version":"1.0.0","Args":["coroot"]}`),
			opsDir("coroot_1.0.0/sysroot/"),
			regular("coroot_1.0.0/sysroot/etc/ssl/certs/ca-certificates.crt", "certs"),
		))
		require.Equal(t, []string{"coroot", "etc/ssl/certs/ca-certificates.crt"},
			sortedGuestPaths(imageFiles(t, store, "eyberg", "coroot", "1.0.0")))
	})

	t.Run("coldframe: a .git directory beside sysroot", func(t *testing.T) {
		store, err := NewOpsStore(t.TempDir())
		require.NoError(t, err)
		writeOpsArchiveAt(t, store, "eyberg", "coldframe", "0.0.1", tarGz(t,
			opsDir("coldframe_0.0.1/"),
			regular("coldframe_0.0.1/.git/HEAD", "ref: refs/heads/main"),
			regular("coldframe_0.0.1/.git/logs/HEAD", "log"),
			regular("coldframe_0.0.1/package.manifest", `{"Program":"coldframe_0.0.1/coldframe"}`),
			opsExec("coldframe_0.0.1/coldframe", "elf"),
			regular("coldframe_0.0.1/sysroot/app/index.html", "<html/>"),
		))
		require.Equal(t, []string{"app/index.html", "coldframe"},
			sortedGuestPaths(imageFiles(t, store, "eyberg", "coldframe", "0.0.1")))
	})

	// The shape of a package that works today and must keep working: the
	// program at the top and again at Args[0] inside sysroot, a /db data
	// directory and an empty /tmp, and a config.json and README.md at the top
	// that ops leaves out.
	t.Run("postgresql: program copy at the top, db and tmp in sysroot", func(t *testing.T) {
		store, err := NewOpsStore(t.TempDir())
		require.NoError(t, err)
		writeOpsArchiveAt(t, store, "eyberg", "postgresql", "11.3.0", tarGz(t,
			opsDir("postgresql_11.3.0/"),
			regular("postgresql_11.3.0/config.json", `{"Dirs":["usr","db","tmp"]}`),
			opsExec("postgresql_11.3.0/postgres", "postgres elf"),
			opsDir("postgresql_11.3.0/sysroot/"),
			opsDir("postgresql_11.3.0/sysroot/db/"),
			regular("postgresql_11.3.0/sysroot/db/PG_VERSION", "11"),
			opsDir("postgresql_11.3.0/sysroot/tmp/"),
			opsExec("postgresql_11.3.0/sysroot/usr/local/pgsql/bin/postgres", "postgres elf"),
			regular("postgresql_11.3.0/README.md", "readme"),
			regular("postgresql_11.3.0/package.manifest", `{"Program":"postgresql_11.3.0/postgres","Version":"11.3.0","Args":["/usr/local/pgsql/bin/postgres","-D","db"]}`),
		))
		require.Equal(t, []string{
			"db/PG_VERSION",
			"postgres",
			"tmp/",
			"usr/local/pgsql/bin/postgres",
		}, sortedGuestPaths(imageFiles(t, store, "eyberg", "postgresql", "11.3.0")))
	})

	// A program at the top that is a link into sysroot/ (left as a link on
	// Linux, copied elsewhere) is listed by the file it leads to.
	t.Run("program at the top is a link into sysroot", func(t *testing.T) {
		store, err := NewOpsStore(t.TempDir())
		require.NoError(t, err)
		writeOpsArchiveAt(t, store, "acme", "linked", "1.0", tarGz(t,
			regular("linked_1.0/package.manifest", `{"Program":"linked_1.0/app"}`),
			opsExec("linked_1.0/sysroot/opt/app/bin/app", "app elf"),
			tarEntry{hdr: tar.Header{Name: "linked_1.0/app", Typeflag: tar.TypeSymlink, Linkname: "sysroot/opt/app/bin/app", Mode: 0o777}},
		))
		files := imageFiles(t, store, "acme", "linked", "1.0")
		require.Equal(t, []string{"app", "opt/app/bin/app"}, sortedGuestPaths(files))
		body, err := os.ReadFile(files["app"].HostPath)
		require.NoError(t, err)
		require.Equal(t, "app elf", string(body))
	})

	// With no manifest to name a program, nothing leaves the package top:
	// the build then reports that it has no program, instead of packing
	// whatever sits beside sysroot/.
	for name, manifest := range map[string][]tarEntry{
		"no package.manifest":        nil,
		"malformed package.manifest": {regular("broken_1.0/package.manifest", `{"Program":`)},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := NewOpsStore(t.TempDir())
			require.NoError(t, err)
			writeOpsArchiveAt(t, store, "acme", "broken", "1.0", tarGz(t, append(manifest,
				opsExec("broken_1.0/app", "elf"),
				regular("broken_1.0/README.md", "readme"),
				regular("broken_1.0/sysroot/lib/libc.so.6", "libc"),
			)...))
			require.Equal(t, []string{"lib/libc.so.6"},
				sortedGuestPaths(imageFiles(t, store, "acme", "broken", "1.0")))
		})
	}

	// jerboa runs a manifest with no Program from Args[0]; a relative Args[0]
	// names the file at the package top, which stays in the image.
	t.Run("no Program: relative Args[0] at the top", func(t *testing.T) {
		store, err := NewOpsStore(t.TempDir())
		require.NoError(t, err)
		writeOpsArchiveAt(t, store, "acme", "tool", "1.0", tarGz(t,
			regular("tool_1.0/package.manifest", `{"Args":["tool","--serve"]}`),
			opsExec("tool_1.0/tool", "elf"),
			regular("tool_1.0/NOTES", "notes"),
			regular("tool_1.0/sysroot/lib/libc.so.6", "libc"),
		))
		require.Equal(t, []string{"lib/libc.so.6", "tool"},
			sortedGuestPaths(imageFiles(t, store, "acme", "tool", "1.0")))
	})
}

func TestOpsPackageManifestConfig_TopLevelProgram(t *testing.T) {
	for _, tc := range []struct {
		cfg  OpsPackageManifestConfig
		want string
	}{
		{OpsPackageManifestConfig{Program: "postgresql_11.3.0/postgres"}, "postgres"},
		{OpsPackageManifestConfig{Program: "node"}, "node"},
		{OpsPackageManifestConfig{Program: "/usr/bin/java", Args: []string{"java"}}, ""},
		{OpsPackageManifestConfig{Args: []string{"tool"}}, "tool"},
		{OpsPackageManifestConfig{Args: []string{"/usr/bin/tool"}}, ""},
		{OpsPackageManifestConfig{Program: "pkg/.."}, ""},
		{OpsPackageManifestConfig{}, ""},
	} {
		require.Equal(t, tc.want, tc.cfg.TopLevelProgram(), "%+v", tc.cfg)
	}
}
