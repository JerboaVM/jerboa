package apiserver

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/image"
)

// minimalLinuxELF returns a minimal static Linux ELF64 executable header
// accepted by pkg.ValidateImageWithBaseTar on every host OS.
func minimalLinuxELF() []byte {
	b := make([]byte, 64)
	copy(b[0:4], []byte{0x7f, 'E', 'L', 'F'})
	b[4] = 2                                    // ELFCLASS64
	b[5] = 1                                    // ELFDATA2LSB
	b[6] = 1                                    // EV_CURRENT
	binary.LittleEndian.PutUint16(b[16:18], 2)  // ET_EXEC
	binary.LittleEndian.PutUint16(b[18:20], 62) // EM_X86_64
	binary.LittleEndian.PutUint32(b[20:24], 1)  // EV_CURRENT
	binary.LittleEndian.PutUint16(b[52:54], 64) // e_ehsize
	return b
}

// TestExtractBuildContextPreservesModeEndToEnd verifies the full daemon path
// from tar build-context upload through extractBuildContext and image.Builder
// into burrow mkfs --from-tar, even when the host filesystem drops execute
// bits on extracted temp files (as Windows NTFS does).
func TestExtractBuildContextPreservesModeEndToEnd(t *testing.T) {
	elf := minimalLinuxELF()
	var upload bytes.Buffer
	tw := tar.NewWriter(&upload)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "program", Mode: 0o755, Size: int64(len(elf)), Typeflag: tar.TypeReg,
	}))
	_, err := tw.Write(elf)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "etc/app.conf", Mode: 0o640, Size: 2, Typeflag: tar.TypeReg,
	}))
	_, err = tw.Write([]byte("ok"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	extractDir := t.TempDir()
	files, err := extractBuildContext(&upload, extractDir)
	require.NoError(t, err)

	extractedModes := map[string]os.FileMode{}
	for _, f := range files {
		extractedModes[f.GuestPath] = f.Mode
		if f.GuestPath == "program" {
			// Simulate Windows NTFS stripping the Unix execute bit on disk.
			require.NoError(t, os.Chmod(f.HostPath, 0o644)) //nolint:gosec // simulates NTFS 0666
		}
	}
	require.Equal(t, os.FileMode(0o755), extractedModes["program"])
	require.Equal(t, os.FileMode(0o640), extractedModes["etc/app.conf"])

	// Base image tar whose /program is replaced by the extracted multi-stage binary.
	baseTar := filepath.Join(t.TempDir(), "base.tar")
	bf, err := os.Create(baseTar)
	require.NoError(t, err)
	btw := tar.NewWriter(bf)
	require.NoError(t, btw.WriteHeader(&tar.Header{
		Name: "program", Mode: 0o755, Size: int64(len(elf)), Typeflag: tar.TypeReg, Format: tar.FormatPAX,
	}))
	_, err = btw.Write(elf)
	require.NoError(t, err)
	require.NoError(t, btw.Close())
	require.NoError(t, bf.Close())

	stagedModes := map[string]int64{}
	fakeBurrow := func(ctx context.Context, args ...string) *exec.Cmd {
		if len(args) >= 2 && args[0] == "mkfs" {
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--from-tar" {
					f, openErr := os.Open(args[i+1])
					require.NoError(t, openErr)
					tr := tar.NewReader(f)
					for {
						hdr, nextErr := tr.Next()
						if errors.Is(nextErr, io.EOF) {
							break
						}
						require.NoError(t, nextErr)
						stagedModes[hdr.Name] = hdr.Mode
					}
					require.NoError(t, f.Close())
				}
			}
			require.NoError(t, os.WriteFile(args[1], []byte("BURROWFS\n"), 0o644))
		}
		if runtime.GOOS == "windows" {
			return exec.CommandContext(ctx, "cmd", "/c", "exit", "0")
		}
		return exec.CommandContext(ctx, "true")
	}

	store, err := image.NewStore(t.TempDir())
	require.NoError(t, err)
	_, err = image.NewBuilder(store).Build(context.Background(), image.BuildConfig{
		Name:        "staged-mode-test",
		Tag:         "v1",
		Platform:    "linux/amd64",
		BaseTar:     baseTar,
		ProgramPath: "/program",
		PkgFiles:    files,
		BurrowRun:   fakeBurrow,
		Output:      io.Discard,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0o755), stagedModes["program"])
	require.Equal(t, int64(0o640), stagedModes["etc/app.conf"])
}
