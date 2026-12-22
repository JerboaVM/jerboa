package pkg

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestArchivePackageContentDigestMatchesGo runs scripts/release/archive-package.py
// on a synthetic recipe output and verifies its content_digest equals Go's
// ContentDigest byte for byte so the two implementations cannot drift.
func TestArchivePackageContentDigestMatchesGo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bit normalization test runs on Unix")
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "release", "archive-package.py"))
	require.NoError(t, err)
	if _, err := os.Stat(script); err != nil {
		t.Skip("archive-package.py not found")
	}

	work := t.TempDir()
	pkgRoot := filepath.Join(work, "dist", "pkg", "postgresql", "18.7")
	pgData := filepath.Join(pkgRoot, "rootfs", "var", "lib", "postgresql", "data")
	require.NoError(t, os.MkdirAll(filepath.Join(pgData, "empty_dir"), 0o755))
	binPath := filepath.Join(pkgRoot, "postgres")
	verPath := filepath.Join(pgData, "PG_VERSION")
	require.NoError(t, os.WriteFile(binPath, []byte("not-elf-binary"), 0o755))
	require.NoError(t, os.WriteFile(verPath, []byte("18\n"), 0o644))

	home := filepath.Join(work, "home")
	cmd := exec.Command(py, script)
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"PACKAGE_NAME=postgresql",
		"PACKAGE_VERSION=18.7",
		"SOURCE_DATE_EPOCH=1704067200",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "archive-package.py failed: %s", string(out))

	matches, err := filepath.Glob(filepath.Join(home, ".jerboa", "packages", "postgresql", "18.7", "*", "meta.json"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	var meta struct {
		ContentDigest string `json:"content_digest"`
	}
	raw, err := os.ReadFile(matches[0])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &meta))

	want, err := ContentDigest([]File{
		{HostPath: binPath, GuestPath: "usr/local/bin/postgres"},
		{HostPath: verPath, GuestPath: "var/lib/postgresql/data/PG_VERSION"},
		{GuestPath: "var/lib/postgresql/data/empty_dir", IsDir: true},
	})
	require.NoError(t, err)
	require.Equal(t, want, meta.ContentDigest)
}
