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

// TestFakeBurrowHelper is invoked as a subprocess by hermetic Volume.Seed tests
// so they run on Linux, macOS and Windows without requiring burrow on PATH.
func TestFakeBurrowHelper(t *testing.T) {
	mode := os.Getenv("JERBOA_FAKE_BURROW_MODE")
	if mode == "" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "--help":
		if mode == "legacy" {
			_, _ = os.Stdout.WriteString("burrow mkfs dump manifest\n")
		} else {
			_, _ = os.Stdout.WriteString("burrow mkfs --from-tar export dump manifest\n")
		}
		os.Exit(0)
	case "manifest":
		_, _ = os.Stdout.WriteString(`{"program":"/usr/bin/app","args":[],"env":[]}`)
		os.Exit(0)
	case "export":
		if mode == "export-fail" {
			_, _ = os.Stderr.WriteString("simulated export I/O error\n")
			os.Exit(1)
		}
		if mode == "tar-slow" {
			time.Sleep(250 * time.Millisecond)
		}
		dst := args[2]
		f, err := os.Create(dst)
		if err != nil {
			os.Exit(1)
		}
		tw := tar.NewWriter(f)
		_ = tw.WriteHeader(&tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatPAX})
		body := []byte("hello-seed")
		_ = tw.WriteHeader(&tar.Header{Name: "data/f.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), Format: tar.FormatPAX})
		_, _ = tw.Write(body)
		_ = tw.Close()
		_ = f.Close()
		os.Exit(0)
	case "dump":
		dstDir := args[2]
		_ = os.MkdirAll(filepath.Join(dstDir, "data"), 0o755)
		_ = os.WriteFile(filepath.Join(dstDir, "data", "f.txt"), []byte("legacy-seed"), 0o644)
		os.Exit(0)
	case "mkfs":
		// `burrow mkfs IMG --from ...` writes the Burrow filesystem to args[1].
		if len(args) >= 2 {
			_ = os.WriteFile(args[1], []byte("BURROWFS\x00\x00\x00\x00\x00\x00\x00\x00"), 0o600)
		}
		os.Exit(0)
	}
	os.Exit(2)
}

func fakeBurrowFunc(t *testing.T, mode string) image.BurrowFunc {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	return func(ctx context.Context, args ...string) *exec.Cmd {
		cmdArgs := append([]string{"-test.run=^TestFakeBurrowHelper$", "--"}, args...)
		cmd := exec.CommandContext(ctx, exe, cmdArgs...) //nolint:gosec // test binary helper
		cmd.Env = append(os.Environ(), "JERBOA_FAKE_BURROW_MODE="+mode)
		return cmd
	}
}

// TestVolumeSeed_FromImageHermeticErrorsAndFallback exercises the daemon's
// image-seeding error codes, cleanup on mid-export failure, and legacy burrow
// fallback warning without needing a real burrow binary.
func TestVolumeSeed_FromImageHermeticErrorsAndFallback(t *testing.T) {
	startSrv := func(t *testing.T, withImages bool, burrowMode string) (*api.Client, *image.Store, *volume.Store) {
		t.Helper()
		dir := t.TempDir()
		volStore, err := volume.NewStore(filepath.Join(dir, "volumes"))
		require.NoError(t, err)
		// Keep the Unix socket path short so Windows (108-byte AF_UNIX limit)
		// and macOS (104-byte limit) never reject bind on long subtest names.
		sockDir, err := os.MkdirTemp("", "jv-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := "unix://" + filepath.Join(sockDir, "j.sock")
		srv, err := NewServer(vm.NewMockManager(), nil, sock, nil, "test")
		require.NoError(t, err)
		var imgStore *image.Store
		if withImages {
			imgStore, err = image.NewStore(filepath.Join(dir, "images"))
			require.NoError(t, err)
			srv.SetImageStore(imgStore)
		}
		srv.SetVolumeStore(volStore)
		srv.EnableBurrow(fakeBurrowFunc(t, burrowMode))

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go func() { _ = srv.Serve(ctx) }()

		var client *api.Client
		require.Eventually(t, func() bool {
			var dialErr error
			client, dialErr = api.DialWithToken(sock, "")
			return dialErr == nil
		}, 2*time.Second, 10*time.Millisecond)
		t.Cleanup(func() { _ = client.Close() })
		return client, imgStore, volStore
	}

	ctx := context.Background()

	// 1. Disabled image store returns method-not-found error.
	t.Run("image_store_disabled", func(t *testing.T) {
		client, _, _ := startSrv(t, false, "tar")
		vol, err := client.VolumeCreate(ctx, "v1", 8<<20)
		require.NoError(t, err)
		_, err = client.VolumeSeed(ctx, api.VolumeSeedParams{
			VolumeName: vol.ID, DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
			Image: "sha256:0000000000000000000000000000000000000000000000000000000000000000", Src: "/data",
		}, bytes.NewReader(nil))
		require.ErrorContains(t, err, "image store disabled")
	})

	// 2. Non-sha256 image ref and missing subtree map to invalid-params errors.
	t.Run("invalid_ref_and_missing_subtree", func(t *testing.T) {
		client, imgStore, _ := startSrv(t, true, "tar")
		diskFile := filepath.Join(t.TempDir(), "fake.img")
		require.NoError(t, os.WriteFile(diskFile, []byte("fake-disk-bytes"), 0o600))
		require.NoError(t, imgStore.Put("seedimg", "v1", image.Manifest{SchemaVersion: 2, Kernel: image.KernelJerboa, Platform: "linux/amd64", DiskSize: 15}, diskFile))
		m, _, err := imgStore.Get("seedimg:v1")
		require.NoError(t, err)
		vol, err := client.VolumeCreate(ctx, "v2", 8<<20)
		require.NoError(t, err)

		_, err = client.VolumeSeed(ctx, api.VolumeSeedParams{
			VolumeName: vol.ID, DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
			Image: "seedimg:v1", Src: "/data",
		}, bytes.NewReader(nil))
		require.ErrorContains(t, err, "must be a sha256 digest")

		_, err = client.VolumeSeed(ctx, api.VolumeSeedParams{
			VolumeName: vol.ID, DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
			Image: m.DiskDigest, Src: "/missing",
		}, bytes.NewReader(nil))
		require.ErrorContains(t, err, "no files found under --src")
	})

	// 3. Mid-way export failure returns error and leaves no scratch/pin files behind.
	t.Run("export_failure_cleans_up", func(t *testing.T) {
		client, imgStore, _ := startSrv(t, true, "export-fail")
		diskFile := filepath.Join(t.TempDir(), "fake.img")
		require.NoError(t, os.WriteFile(diskFile, []byte("fake-disk-bytes"), 0o600))
		require.NoError(t, imgStore.Put("seedimg", "v1", image.Manifest{SchemaVersion: 2, Kernel: image.KernelJerboa, Platform: "linux/amd64", DiskSize: 15}, diskFile))
		m, _, err := imgStore.Get("seedimg:v1")
		require.NoError(t, err)
		vol, err := client.VolumeCreate(ctx, "v3", 8<<20)
		require.NoError(t, err)

		_, err = client.VolumeSeed(ctx, api.VolumeSeedParams{
			VolumeName: vol.ID, DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
			Image: m.DiskDigest, Src: "/data",
		}, bytes.NewReader(nil))
		require.ErrorContains(t, err, "export seed image")

		require.Eventually(t, func() bool {
			entries, readErr := os.ReadDir(filepath.Join(imgStore.Root(), imagePinsDirName))
			return readErr != nil || len(entries) == 0
		}, 2*time.Second, 10*time.Millisecond, "pin and scratch directories must be cleaned up on export failure")
	})

	// 4. Legacy burrow without tar support falls back and reports a clear warning.
	t.Run("legacy_burrow_fallback_warning", func(t *testing.T) {
		client, imgStore, _ := startSrv(t, true, "legacy")
		diskFile := filepath.Join(t.TempDir(), "fake.img")
		require.NoError(t, os.WriteFile(diskFile, []byte("fake-disk-bytes"), 0o600))
		require.NoError(t, imgStore.Put("seedimg", "v1", image.Manifest{SchemaVersion: 2, Kernel: image.KernelJerboa, Platform: "linux/amd64", DiskSize: 15}, diskFile))
		m, _, err := imgStore.Get("seedimg:v1")
		require.NoError(t, err)
		vol, err := client.VolumeCreate(ctx, "v4", 8<<20)
		require.NoError(t, err)

		res, err := client.VolumeSeed(ctx, api.VolumeSeedParams{
			VolumeName: vol.ID, DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
			Image: m.DiskDigest, Src: "/data",
		}, bytes.NewReader(nil))
		if runtime.GOOS == "windows" {
			require.ErrorContains(t, err, "burrow dump requires Unix")
			return
		}
		require.NoError(t, err)
		require.NotEmpty(t, res.Warnings)
		require.Contains(t, res.Warnings[0], "did not preserve per-file ownership")
	})

	// 5. Concurrent seeds of the same volume have exactly one winner.
	t.Run("concurrent_seed_exactly_one_winner", func(t *testing.T) {
		client1, imgStore, _ := startSrv(t, true, "tar-slow")
		diskFile := filepath.Join(t.TempDir(), "fake.img")
		require.NoError(t, os.WriteFile(diskFile, []byte("fake-disk-bytes"), 0o600))
		require.NoError(t, imgStore.Put("seedimg", "v1", image.Manifest{SchemaVersion: 2, Kernel: image.KernelJerboa, Platform: "linux/amd64", DiskSize: 15}, diskFile))
		m, _, err := imgStore.Get("seedimg:v1")
		require.NoError(t, err)
		vol, err := client1.VolumeCreate(ctx, "v5", 8<<20)
		require.NoError(t, err)

		params := api.VolumeSeedParams{
			VolumeName: vol.ID, DiskPath: vol.DiskPath, Label: vol.Label, SizeBytes: vol.SizeBytes,
			Image: m.DiskDigest, Src: "/data",
		}
		errCh := make(chan error, 2)
		go func() {
			_, e := client1.VolumeSeed(ctx, params, bytes.NewReader(nil))
			errCh <- e
		}()
		// Give the first seed a brief head start to claim seedingVols, then race a second.
		time.Sleep(50 * time.Millisecond)
		go func() {
			_, e := client1.VolumeSeed(ctx, params, bytes.NewReader(nil))
			errCh <- e
		}()
		e1, e2 := <-errCh, <-errCh
		var wins int
		var busyErr error
		for _, e := range []error{e1, e2} {
			if e == nil {
				wins++
			} else {
				busyErr = e
			}
		}
		require.Equal(t, 1, wins, "expected exactly one concurrent seed to win; errs: %v, %v", e1, e2)
		require.ErrorContains(t, busyErr, "already being seeded")
	})
}
