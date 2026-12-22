package apiserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPinImageDisk_SameDirHardlinkAndCleanup(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "disk.img")
	require.NoError(t, os.WriteFile(src, []byte("burrow-image-bytes"), 0o600))

	pinned, cleanup, err := pinImageDisk(src)
	require.NoError(t, err)
	// Pin directory lives alongside the image disk so os.Link stays on the same filesystem.
	require.Equal(t, dir, filepath.Dir(filepath.Dir(pinned)))

	// Unlinking the original disk must not break reading through the pinned link.
	require.NoError(t, os.Remove(src))
	got, err := os.ReadFile(pinned)
	require.NoError(t, err)
	require.Equal(t, "burrow-image-bytes", string(got))

	pinDir := filepath.Dir(pinned)
	cleanup()
	_, err = os.Stat(pinDir)
	require.True(t, os.IsNotExist(err))
}

func TestValidateBaseRef(t *testing.T) {
	require.NoError(t, validateBaseRef(""))
	require.NoError(t, validateBaseRef("jerboa/python:3.12"))
	require.NoError(t, validateBaseRef("registry.example.com:5000/org/app:v1.2@sha256:abc"))

	require.ErrorContains(t, validateBaseRef(strings.Repeat("a", 257)), "256 bytes")
	require.Error(t, validateBaseRef(" jerboa/python:3.12"))
	require.Error(t, validateBaseRef("jerboa/python:3.12\n"))
	require.Error(t, validateBaseRef("jerboa/python:3.12\x00"))
	require.Error(t, validateBaseRef(`jerboa/"bad"`))
}
