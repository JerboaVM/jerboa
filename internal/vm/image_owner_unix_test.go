//go:build linux || (darwin && arm64)

package vm

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrepareBootDiskOwned_ChecksTheImageOnEveryStart(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "disk.img"), filepath.Join(dir, "disks", "boot")
	require.NoError(t, os.WriteFile(src, []byte("user image"), 0o600))
	self := uint32(os.Getuid()) //nolint:gosec // uids fit in 32 bits
	require.NoError(t, prepareBootDiskOwned(dst, src, &self, "", 0, nil))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "user image", string(got))

	// The path now names a file that is not the recorded user's.
	other := self + 12345
	if os.Getuid() == 0 {
		t.Skip("root owns every file it writes")
	}
	require.ErrorContains(t, prepareBootDiskOwned(dst, src, &other, "", 0, nil), "no longer owned")

	// A symlink put in place of the image is not followed.
	target := filepath.Join(dir, "elsewhere.img")
	require.NoError(t, os.WriteFile(target, []byte("other image"), 0o600))
	require.NoError(t, os.Remove(src))
	require.NoError(t, os.Symlink(target, src))
	require.Error(t, prepareBootDiskOwned(dst, src, &self, "", 0, nil))
	// Without a recorded owner (an image of the store, or the daemon's own
	// user) the path is cloned as before.
	require.NoError(t, prepareBootDiskOwned(dst, src, nil, "", 0, nil))
}

func TestOpenOwnedImage_RefusesNonRegularFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	_, err := openOwnedImage(fifo, uint32(os.Getuid())) //nolint:gosec // uids fit in 32 bits
	require.ErrorContains(t, err, "not a regular file")
	_, err = openOwnedImage(dir, uint32(os.Getuid())) //nolint:gosec // uids fit in 32 bits
	require.ErrorContains(t, err, "not a regular file")
}
