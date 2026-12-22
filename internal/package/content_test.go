package pkg

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Only the executable bit and the bytes of each file at its guest path count.
func TestContentDigest_Inputs(t *testing.T) {
	root := t.TempDir()
	write := func(name, data string, mode os.FileMode) string {
		p := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(p, []byte(data), mode))
		require.NoError(t, os.Chmod(p, mode))
		return p
	}
	a := write("a", "same", 0o644)
	b := write("b", "same", 0o600)
	x := write("x", "same", 0o755)

	base, err := ContentDigest([]File{{HostPath: a, GuestPath: "/f"}})
	require.NoError(t, err)
	require.True(t, ValidContentDigest(base))
	same, err := ContentDigest([]File{{HostPath: b, GuestPath: "f"}, {GuestPath: "dir", IsDir: true}})
	require.NoError(t, err)
	require.Equal(t, base, same)

	exec, err := ContentDigest([]File{{HostPath: x, GuestPath: "/f"}})
	require.NoError(t, err)
	require.NotEqual(t, base, exec)
	moved, err := ContentDigest([]File{{HostPath: a, GuestPath: "/g"}})
	require.NoError(t, err)
	require.NotEqual(t, base, moved)

	bad := Reference{
		Source:        "jerboa",
		Name:          "app",
		Version:       "1.0.0",
		Platform:      "linux/amd64",
		SHA256:        "00000000000000000000000000000000000000000000000000000000000000aa",
		ContentDigest: "md5:abc",
	}
	require.Error(t, ValidateReferences([]Reference{bad}, "linux/amd64"))
}
