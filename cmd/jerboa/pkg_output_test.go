//go:build linux

package main

import (
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

// captureLog collects what the standard logger, and through it slog's
// default handler, prints while the test runs.
// The buffer is locked: daemons of other tests (a VM that ends after its
// test did) log through the same logger while this test reads it.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return buf
}

// pkg get and pkg create say what they did in a line of their own; the
// store's log records are not printed as raw "INFO package ..." lines.
func TestPkgGetAndCreatePrintNoLogLines(t *testing.T) {
	archiveData := createTestPackageArchive(t, map[string]string{"bin/app": "binary"})
	ts, configure := startPkgServer(t)
	configure(pkg.Index{
		Packages: map[string][]pkg.Package{
			"quiet": {{Name: "quiet", Version: "1.0.0", Runtime: "test", Size: int64(len(archiveData)), URL: ts.URL + "/quiet.tar.gz"}},
		},
	}, map[string][]byte{"/quiet.tar.gz": archiveData})

	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()
	logs := captureLog(t)

	out := execRoot(t, socketPath, storePath, "pkg", "get", "quiet:1.0.0", "--source", "jerboa")
	require.Contains(t, out, "installed")

	binaryPath := filepath.Join(t.TempDir(), "myapp")
	require.NoError(t, os.WriteFile(binaryPath, validPackageELF(), 0o755)) //nolint:gosec // test executable
	out = execRoot(t, socketPath, storePath, "pkg", "create", "myapp:1.0.0", binaryPath)
	require.Contains(t, out, "created")

	// Daemons of tests running in parallel log through the same logger: only
	// the package store's records concern these commands.
	require.NotRegexp(t, `INFO (ops package|package|downloading)`, logs.String(), "log lines printed by pkg get / pkg create")
}

// pkg remove with no --source removes a package pkg list shows under JERBOA
// PACKAGES, and says which platform it was for.
func TestPkgRemoveWithoutSourceFindsAJerboaPackage(t *testing.T) {
	origStoreDir := pkgStoreDir
	pkgStoreDir = t.TempDir()
	t.Cleanup(func() { pkgStoreDir = origStoreDir })
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	binaryPath := filepath.Join(t.TempDir(), "bb")
	require.NoError(t, os.WriteFile(binaryPath, validPackageELF(), 0o755)) //nolint:gosec // test executable
	execRoot(t, socketPath, storePath, "pkg", "create", "bb:1.0", binaryPath)
	require.Contains(t, execRoot(t, socketPath, storePath, "pkg", "list"), "bb")

	out := execRoot(t, socketPath, storePath, "pkg", "remove", "bb:1.0")
	require.Regexp(t, `Removed package bb 1\.0 \(linux/(amd64|arm64)\)\.`, out)
	require.NotContains(t, execRoot(t, socketPath, storePath, "pkg", "list", "--source", "jerboa"), "bb")

	execRoot(t, socketPath, storePath, "pkg", "create", "bb:1.0", binaryPath)
	out = execRoot(t, socketPath, storePath, "pkg", "remove", "bb")
	require.Regexp(t, `Removed all versions of package bb \(linux/(amd64|arm64)\)\.`, out)
}
