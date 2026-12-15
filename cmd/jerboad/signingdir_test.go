package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The signing directory is the flag, else JERBOA_SIGNING_DIR, else
// ~/.jerboa, and never a path relative to the daemon's working directory.
func TestResolveSigningDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".jerboa")
	flag := filepath.Join(t.TempDir(), "flag")
	env := filepath.Join(t.TempDir(), "env")
	getenv := func(v string) func(string) string {
		return func(k string) string {
			if k == "JERBOA_SIGNING_DIR" {
				return v
			}
			return ""
		}
	}
	dir, err := resolveSigningDir(flag, getenv(env), home)
	require.NoError(t, err)
	require.Equal(t, flag, dir)
	dir, err = resolveSigningDir("", getenv(env), home)
	require.NoError(t, err)
	require.Equal(t, env, dir)
	dir, err = resolveSigningDir("", getenv(""), home)
	require.NoError(t, err)
	require.Equal(t, home, dir)

	_, err = resolveSigningDir("", getenv(""), "")
	require.ErrorContains(t, err, "--signing-dir")
	_, err = resolveSigningDir(".jerboa", getenv(""), home)
	require.ErrorContains(t, err, "not an absolute path")
	_, err = resolveSigningDir("", getenv("rel/dir"), home)
	require.ErrorContains(t, err, "JERBOA_SIGNING_DIR")
}
