package apiserver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/image"
)

func TestPinImageDisk_HardlinkAndCleanup(t *testing.T) {
	storeRoot := t.TempDir()
	pinRoot := filepath.Join(storeRoot, imagePinsDirName)
	imgDir := filepath.Join(storeRoot, "abc")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	src := filepath.Join(imgDir, "disk.img")
	require.NoError(t, os.WriteFile(src, []byte("burrow-image-bytes"), 0o600))

	pin, err := startPinImageDisk(pinRoot, src)
	require.NoError(t, err)
	require.Nil(t, pin.src, "same-filesystem pin should hardlink without opening copy fallback")

	pinned, cleanup, err := pin.finish()
	require.NoError(t, err)
	require.Equal(t, pinRoot, filepath.Dir(filepath.Dir(pinned)))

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

func TestPinImageDisk_CopyFallbackOutsideLock(t *testing.T) {
	storeRoot := t.TempDir()
	pinRoot := filepath.Join(storeRoot, imagePinsDirName)
	src := filepath.Join(storeRoot, "disk.img")
	require.NoError(t, os.WriteFile(src, []byte("copy-fallback-bytes"), 0o600))

	noLink := func(string, string) error { return errors.New("hard links unsupported") }
	pin, err := startPinImageDiskWithLink(pinRoot, src, noLink)
	require.NoError(t, err)
	require.NotNil(t, pin.src, "fallback should keep open fd so copy runs after lock release")

	// Even if Image.Remove unlinks src after resourceMu is released, finish()
	// still copies the pinned inode bytes (on Unix; Windows blocks unlink of
	// open handles, which also prevents removal).
	_ = os.Remove(src)

	pinned, cleanup, err := pin.finish()
	require.NoError(t, err)
	defer cleanup()

	got, err := os.ReadFile(pinned)
	require.NoError(t, err)
	require.Equal(t, "copy-fallback-bytes", string(got))
}

func TestSweepImagePins(t *testing.T) {
	storeRoot := t.TempDir()
	imgStore, err := image.NewStore(storeRoot)
	require.NoError(t, err)
	stale := filepath.Join(storeRoot, imagePinsDirName, "pin-crashed", "disk.img")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o700))
	require.NoError(t, os.WriteFile(stale, []byte("leftover"), 0o600))

	s := &Server{imgStore: imgStore}
	s.sweepImagePins()

	_, err = os.Stat(filepath.Join(storeRoot, imagePinsDirName))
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
