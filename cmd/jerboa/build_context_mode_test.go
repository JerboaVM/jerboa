package main

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

// TestBuildContextHonorsExplicitFileMode verifies that pkg.File.Mode overrides
// the host filesystem's permission bits (e.g. a compiled stage binary copied
// via [[stages.copy_from]] on Windows where NTFS reports 0666).
func TestBuildContextHonorsExplicitFileMode(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "staged-bin")
	require.NoError(t, os.WriteFile(staged, []byte("elf-binary"), 0o644)) //nolint:gosec // test fixture simulates non-executable NTFS mode
	dataFile := filepath.Join(dir, "config.txt")
	require.NoError(t, os.WriteFile(dataFile, []byte("hello"), 0o600))

	r := buildContextReader(pkg.File{}, "/program", []pkg.File{
		{HostPath: staged, GuestPath: "program", Mode: 0o755},
		{HostPath: dataFile, GuestPath: "etc/config.txt"},
	})
	defer func() { _ = r.Close() }()

	modes := map[string]int64{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		modes[hdr.Name] = hdr.Mode
	}
	require.Equal(t, int64(0o755), modes["program"])
	info, err := os.Stat(dataFile)
	require.NoError(t, err)
	require.Equal(t, int64(info.Mode().Perm()), modes["etc/config.txt"])
}
