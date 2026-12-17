//go:build !unix

package api

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSocketDirPrivate_InsideTheProfileOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	require.True(t, socketDirPrivate(filepath.Join(home, ".jerboa", "jerboad.sock")))
	require.False(t, socketDirPrivate(filepath.Join(filepath.Dir(home), "elsewhere", "jerboad.sock")))
	require.False(t, socketDirPrivate(filepath.Join(home, "..", "x.sock")))
}
