package main

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

// A directory becomes the volume's tree as it is: its files at their paths
// relative to it, and its directories, empty ones included.
func TestDirSeedFiles(t *testing.T) {
	// Host paths are those of the directory itself, past any link above it
	// (/var on macOS).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "conf.d"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "empty"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nginx.conf"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conf.d", "site.conf"), []byte("y"), 0o644))

	files, err := dirSeedFiles("--from-dir", dir)
	require.NoError(t, err)
	for i := range files {
		// A file carries what the walk saw, so the stream can check it is
		// still that file; a directory has nothing to check.
		require.Equal(t, files[i].IsDir, files[i].Walked == nil, files[i].GuestPath)
		files[i].Walked = nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].GuestPath < files[j].GuestPath })
	require.Equal(t, []pkg.File{
		{GuestPath: "conf.d", IsDir: true},
		{HostPath: filepath.Join(dir, "conf.d", "site.conf"), GuestPath: "conf.d/site.conf"},
		{GuestPath: "empty", IsDir: true},
		{HostPath: filepath.Join(dir, "nginx.conf"), GuestPath: "nginx.conf"},
	}, files)
}

// A link could take the seed outside the directory: it is refused, not
// followed. So are a missing directory, a file and an empty directory.
func TestDirSeedFilesRefuses(t *testing.T) {
	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(dir, "passwd")))
		_, err := dirSeedFiles("--from-dir", dir)
		require.ErrorContains(t, err, "links are not followed")
	}

	_, err := dirSeedFiles("--from-dir", filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)

	file := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	_, err = dirSeedFiles("--from-dir", file)
	require.ErrorContains(t, err, "not a directory")

	_, err = dirSeedFiles("--from-dir", t.TempDir())
	require.ErrorContains(t, err, "is empty")
}

// A file replaced by a link between the walk and the stream (another process
// swapping site.conf for a link to a key) is refused, not followed into the
// volume.
func TestDirSeedFilesRefusesAFileSwappedForALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	dir := t.TempDir()
	conf := filepath.Join(dir, "site.conf")
	require.NoError(t, os.WriteFile(conf, []byte("x"), 0o644))
	secret := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(secret, []byte("SECRET"), 0o600))

	files, err := dirSeedFiles("--from-dir", dir)
	require.NoError(t, err)
	require.NoError(t, os.Remove(conf))
	require.NoError(t, os.Symlink(secret, conf))

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.Error(t, writePkgFiles(tw, files))
	require.NotContains(t, buf.String(), "SECRET")
}

// A directory named through a link (/tmp on macOS is one) is seeded with
// what the directory holds, not refused as empty: the walk would otherwise
// stop at the link. A link inside it is still refused.
func TestDirSeedFilesThroughALinkedRoot(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "my.cnf"), []byte("x"), 0o644))
	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}

	files, err := dirSeedFiles("--from-dir", link)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "my.cnf", files[0].GuestPath)
	// The temporary directory may itself be under a link (/var on macOS).
	want, err := filepath.EvalSymlinks(filepath.Join(dir, "my.cnf"))
	require.NoError(t, err)
	require.Equal(t, want, files[0].HostPath)

	require.NoError(t, os.Symlink(filepath.Join(dir, "my.cnf"), filepath.Join(dir, "inner")))
	_, err = dirSeedFiles("--from-dir", link)
	require.ErrorContains(t, err, "links are not followed")
}
