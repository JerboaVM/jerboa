package apiserver

import (
	"archive/tar"
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractBuildContextPreservesMode(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "program", Mode: 0o755, Size: 4, Typeflag: tar.TypeReg,
	}))
	_, err := tw.Write([]byte("elf!"))
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "etc/app.conf", Mode: 0o640, Size: 2, Typeflag: tar.TypeReg,
	}))
	_, err = tw.Write([]byte("ok"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	files, err := extractBuildContext(&buf, t.TempDir())
	require.NoError(t, err)
	modes := map[string]os.FileMode{}
	for _, f := range files {
		modes[f.GuestPath] = f.Mode
	}
	require.Equal(t, os.FileMode(0o755), modes["program"])
	require.Equal(t, os.FileMode(0o640), modes["etc/app.conf"])
}
