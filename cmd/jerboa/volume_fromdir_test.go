package main

import (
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
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "conf.d"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "empty"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nginx.conf"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conf.d", "site.conf"), []byte("y"), 0o644))

	files, err := dirSeedFiles(dir)
	require.NoError(t, err)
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
		_, err := dirSeedFiles(dir)
		require.ErrorContains(t, err, "links are not followed")
	}

	_, err := dirSeedFiles(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)

	file := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	_, err = dirSeedFiles(file)
	require.ErrorContains(t, err, "not a directory")

	_, err = dirSeedFiles(t.TempDir())
	require.ErrorContains(t, err, "is empty")
}
