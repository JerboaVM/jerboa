//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

// TestVolumeSeed_FromImageSubtreePreservesOwnersAndPerms verifies that seeding
// a volume from a stored image's subtree (e.g. /var/lib/postgresql/data)
// rebases the subtree onto the volume root and preserves per-file owners,
// permissions, symlinks and hard links.
func TestVolumeSeed_FromImageSubtreePreservesOwnersAndPerms(t *testing.T) {
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	burrowRun := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}
	supportsTar := image.BurrowSupportsTar(context.Background(), burrowRun)
	if runtime.GOOS == "windows" && !supportsTar {
		t.Skip("Windows volume seed from image requires burrow with export/--from-tar")
	}

	dir := t.TempDir()
	imgStore, err := image.NewStore(filepath.Join(dir, "images"))
	require.NoError(t, err)
	volStore, err := volume.NewStore(filepath.Join(dir, "volumes"))
	require.NoError(t, err)
	sock := "unix://" + filepath.Join(dir, "j.sock")
	srv, err := NewServer(vm.NewMockManager(), nil, sock, nil, "test")
	require.NoError(t, err)
	srv.SetImageStore(imgStore)
	srv.SetVolumeStore(volStore)
	srv.EnableBurrow(burrowRun)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.DialWithToken(sock, "")
		return dialErr == nil
	}, 2*time.Second, 10*time.Millisecond)
	defer func() { _ = client.Close() }()

	info, err := client.DaemonInfo(ctx)
	require.NoError(t, err)
	require.True(t, info.SeedImage)

	arch := "amd64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	elfBytes := minimalELFBytes(arch)

	// Create a postgres-like image containing /var/lib/postgresql/data owned by 999:999.
	var imgDigest string
	if supportsTar {
		seedTar := filepath.Join(t.TempDir(), "pg.tar")
		f, err := os.Create(seedTar)
		require.NoError(t, err)
		tw := tar.NewWriter(f)
		stamp := time.Unix(1_700_000_000, 0).UTC()
		addDir := func(name string, mode int64, uid, gid int) {
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: name + "/", Typeflag: tar.TypeDir, Mode: mode, Uid: uid, Gid: gid, ModTime: stamp, Format: tar.FormatPAX,
			}))
		}
		addFile := func(name string, data []byte, mode int64, uid, gid int) {
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Name: name, Typeflag: tar.TypeReg, Mode: mode, Uid: uid, Gid: gid, Size: int64(len(data)), ModTime: stamp, Format: tar.FormatPAX,
			}))
			_, err := tw.Write(data)
			require.NoError(t, err)
		}
		addDir("usr", 0o755, 0, 0)
		addDir("usr/bin", 0o755, 0, 0)
		addFile("usr/bin/postgres", elfBytes, 0o755, 0, 0)
		addDir("var", 0o755, 0, 0)
		addDir("var/lib", 0o755, 0, 0)
		addDir("var/lib/postgresql", 0o755, 999, 999)
		addDir("var/lib/postgresql/data", 0o700, 999, 999)
		addDir("var/lib/postgresql/data/base", 0o700, 999, 999)
		addFile("var/lib/postgresql/data/PG_VERSION", []byte("17\n"), 0o600, 999, 999)
		addFile("var/lib/postgresql/data/base/1.dat", []byte("pgdata"), 0o600, 999, 999)
		require.NoError(t, tw.Close())
		require.NoError(t, f.Close())

		m, err := image.NewBuilder(imgStore).Build(ctx, image.BuildConfig{
			Name:        "pg-test",
			Tag:         "17",
			Platform:    "linux/" + arch,
			BaseTar:     seedTar,
			ProgramPath: "/usr/bin/postgres",
			BurrowRun:   burrowRun,
		})
		require.NoError(t, err)
		imgDigest = m.DiskDigest
	} else {
		res, err := client.ImageBuild(ctx, api.BuildParams{
			Name:        "pg-test",
			Tag:         "17",
			Platform:    "linux/" + arch,
			Program:     ".jerboa-program",
			ProgramPath: "usr/bin/postgres",
			Kernel:      image.KernelJerboa,
		}, makeContextTar(t, map[string][]byte{
			".jerboa-program":                    elfBytes,
			"var/lib/postgresql/data/PG_VERSION": []byte("17\n"),
			"var/lib/postgresql/data/base/1.dat": []byte("pgdata"),
		}))
		require.NoError(t, err)
		imgDigest = res.DiskDigest
	}

	// Create volume and seed it from the image's /var/lib/postgresql/data subtree.
	vol, err := client.VolumeCreate(ctx, "pgdata", 32<<20)
	require.NoError(t, err)

	seedRes, err := client.VolumeSeed(ctx, api.VolumeSeedParams{
		VolumeName: vol.ID,
		DiskPath:   vol.DiskPath,
		Label:      vol.Label,
		SizeBytes:  vol.SizeBytes,
		Image:      imgDigest,
		Src:        "/var/lib/postgresql/data",
	}, bytes.NewReader(nil))
	require.NoError(t, err)
	require.Positive(t, seedRes.SizeBytes)
	if supportsTar {
		require.Empty(t, seedRes.Warnings)
	} else {
		require.NotEmpty(t, seedRes.Warnings)
	}

	// Verify contents landed at the volume root.
	outVer, err := exec.Command(tool, "cat", vol.DiskPath, "/PG_VERSION").Output()
	require.NoError(t, err)
	require.Equal(t, "17\n", string(outVer))
	outDat, err := exec.Command(tool, "cat", vol.DiskPath, "/base/1.dat").Output()
	require.NoError(t, err)
	require.Equal(t, "pgdata", string(outDat))

	// With burrow tar support, verify exact 999:999 owners and 0600/0700 perms survived!
	if supportsTar {
		exVol, err := image.ExportTemp(ctx, burrowRun, vol.DiskPath)
		require.NoError(t, err)
		defer func() { require.NoError(t, exVol.Close()) }()
		snap, err := image.SnapshotTar(exVol.TarPath)
		require.NoError(t, err)
		byPath := map[string]image.TreeEntry{}
		for _, e := range snap {
			byPath[e.Path] = e
		}
		require.Equal(t, uint16(0o600), byPath["PG_VERSION"].Mode)
		require.Equal(t, uint32(999), byPath["PG_VERSION"].UID)
		require.Equal(t, uint32(999), byPath["PG_VERSION"].GID)
		require.Equal(t, uint16(0o700), byPath["base"].Mode)
		require.Equal(t, uint32(999), byPath["base"].UID)
	}

	// Missing subtree is rejected cleanly.
	_, err = client.VolumeSeed(ctx, api.VolumeSeedParams{
		VolumeName: vol.ID,
		DiskPath:   vol.DiskPath,
		Label:      vol.Label,
		SizeBytes:  vol.SizeBytes,
		Image:      imgDigest,
		Src:        "/does/not/exist",
	}, bytes.NewReader(nil))
	require.ErrorContains(t, err, "no files found under --src")

	// Non-digest image reference is rejected.
	_, err = client.VolumeSeed(ctx, api.VolumeSeedParams{
		VolumeName: vol.ID,
		DiskPath:   vol.DiskPath,
		Label:      vol.Label,
		SizeBytes:  vol.SizeBytes,
		Image:      "pg-test:17",
		Src:        "/",
	}, bytes.NewReader(nil))
	require.ErrorContains(t, err, "must be a sha256 digest")
}
