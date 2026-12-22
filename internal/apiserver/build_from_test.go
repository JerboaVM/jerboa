//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/vm"
)

func minimalELFBytes(arch string) []byte {
	buf := make([]byte, 128)
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = 2                                   // ELFCLASS64
	buf[5] = 1                                   // ELFDATA2LSB
	buf[6] = 1                                   // EV_CURRENT
	binary.LittleEndian.PutUint16(buf[16:18], 2) // ET_EXEC
	machine := uint16(62)                        // EM_X86_64
	if arch == "arm64" {
		machine = 183 // EM_AARCH64
	}
	binary.LittleEndian.PutUint16(buf[18:20], machine)
	binary.LittleEndian.PutUint32(buf[20:24], 1)  // EV_CURRENT
	binary.LittleEndian.PutUint64(buf[32:40], 64) // e_phoff
	binary.LittleEndian.PutUint16(buf[52:54], 64) // e_ehsize
	binary.LittleEndian.PutUint16(buf[54:56], 56) // e_phentsize
	binary.LittleEndian.PutUint16(buf[56:58], 1)  // e_phnum
	// One PT_LOAD program header (static binary, no PT_INTERP / PT_DYNAMIC).
	binary.LittleEndian.PutUint32(buf[64:68], 1) // PT_LOAD
	return buf
}

func makeContextTar(t *testing.T, files map[string][]byte) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, data := range files {
		mode := int64(0o644)
		if name == ".jerboa-program" {
			mode = 0o755
		}
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     mode,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return bytes.NewReader(buf.Bytes())
}

// TestImageBuild_FromChainInheritance verifies image-on-image-on-image (A -> B -> C)
// through the real apiserver RPC layer and real burrow binary: inheriting files,
// program, args, env, user, cwd, fork, memory, cpus, ports, min_disk_size,
// Base provenance in Manifest, and overriding selected settings at each layer.
func TestImageBuild_FromChainInheritance(t *testing.T) {
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	burrowRun := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}
	if runtime.GOOS == "windows" && !image.BurrowSupportsTar(context.Background(), burrowRun) {
		t.Skip("Windows base extraction requires burrow with export/--from-tar")
	}

	dir := t.TempDir()
	imgStore, err := image.NewStore(filepath.Join(dir, "images"))
	require.NoError(t, err)
	sock := "unix://" + filepath.Join(dir, "j.sock")
	srv, err := NewServer(vm.NewMockManager(), nil, sock, nil, "test")
	require.NoError(t, err)
	srv.SetImageStore(imgStore)
	srv.EnableBurrow(burrowRun)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.DialWithToken(sock, "")
		return dialErr == nil
	}, 2*time.Second, 10*time.Millisecond, "server did not start")
	defer func() { _ = client.Close() }()

	info, err := client.DaemonInfo(ctx)
	require.NoError(t, err)
	require.True(t, info.BaseImage)

	arch := "amd64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	plat := "linux/" + arch
	elfBytes := minimalELFBytes(arch)

	// Layer A: base image with rich defaults and kernel manifest.
	resA, err := client.ImageBuild(ctx, api.BuildParams{
		Name:        "base-a",
		Tag:         "v1",
		Platform:    plat,
		Program:     ".jerboa-program",
		ProgramPath: "usr/bin/myruntime",
		Args:        []string{"--base-arg"},
		Env:         map[string]string{"FROM_A": "1", "SHARED": "a"},
		User:        "999:998",
		Cwd:         "/app",
		Fork:        16,
		Memory:      "512M",
		CPUs:        2,
		Ports:       []string{"8080:8080"},
		DiskSize:    "128M",
		Kernel:      image.KernelJerboa,
	}, makeContextTar(t, map[string][]byte{
		".jerboa-program": elfBytes,
		"etc/app.conf":    []byte("v=1\n"),
	}))
	require.NoError(t, err)

	// Plain ImageGet skips reading the kernel manifest (fast metadata lookup).
	fastA, err := client.ImageGet(ctx, "base-a:v1")
	require.NoError(t, err)
	require.Equal(t, resA.DiskDigest, fastA.DiskDigest)
	require.Empty(t, fastA.Program)

	gotA, err := client.ImageGetWithKernel(ctx, "base-a:v1")
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/myruntime", gotA.Program)
	require.Equal(t, []string{"--base-arg"}, gotA.Args)
	require.Equal(t, "999:998", gotA.User)
	require.Equal(t, "/app", gotA.Cwd)
	require.Equal(t, 16, gotA.Fork)
	require.Equal(t, "512M", gotA.Memory)
	require.Equal(t, 2, gotA.CPUs)
	require.Equal(t, []string{"8080:8080"}, gotA.Ports)
	require.Equal(t, int64(128<<20), gotA.MinDisk)

	// Layer B: built from A, adds a file & overrides SHARED env, inherits everything else.
	resB, err := client.ImageBuild(ctx, api.BuildParams{
		Name:      "mid-b",
		Tag:       "v1",
		Platform:  plat,
		BaseImage: resA.DiskDigest,
		BaseRef:   "base-a:v1",
		Env:       map[string]string{"SHARED": "b", "FROM_B": "2"},
		Kernel:    image.KernelJerboa,
	}, makeContextTar(t, map[string][]byte{
		"etc/extra.conf": []byte("extra=yes\n"),
	}))
	require.NoError(t, err)
	require.NotNil(t, resB.Base)
	require.Equal(t, "base-a:v1", resB.Base.Ref)
	require.Equal(t, resA.DiskDigest, resB.Base.DiskDigest)

	gotB, err := client.ImageGetWithKernel(ctx, "mid-b:v1")
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/myruntime", gotB.Program)
	require.Equal(t, []string{"--base-arg"}, gotB.Args)
	require.Equal(t, "999:998", gotB.User)
	require.Equal(t, "/app", gotB.Cwd)
	require.Equal(t, 16, gotB.Fork)
	require.Equal(t, "512M", gotB.Memory)
	require.Equal(t, 2, gotB.CPUs)
	require.Equal(t, []string{"8080:8080"}, gotB.Ports)
	require.Equal(t, int64(128<<20), gotB.MinDisk)
	require.Contains(t, gotB.Env, "FROM_A=1")
	require.Contains(t, gotB.Env, "SHARED=b")
	require.Contains(t, gotB.Env, "FROM_B=2")

	// Layer C: built from B, overrides memory, args, and replaces etc/app.conf.
	resC, err := client.ImageBuild(ctx, api.BuildParams{
		Name:       "top-c",
		Tag:        "v1",
		Platform:   plat,
		BaseImage:  resB.DiskDigest,
		BaseRef:    "mid-b:v1",
		Entrypoint: "app.py",
		Memory:     "1G",
		Kernel:     image.KernelJerboa,
	}, makeContextTar(t, map[string][]byte{
		"app.py":       []byte("print('hi')\n"),
		"etc/app.conf": []byte("v=3\n"),
	}))
	require.NoError(t, err)
	require.NotNil(t, resC.Base)
	require.Equal(t, resB.DiskDigest, resC.Base.DiskDigest)

	gotC, err := client.ImageGetWithKernel(ctx, "top-c:v1")
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/myruntime", gotC.Program)
	require.Equal(t, []string{"/app.py"}, gotC.Args)
	require.Equal(t, "1G", gotC.Memory)
	require.Equal(t, 2, gotC.CPUs) // inherited through B from A
	require.Equal(t, "999:998", gotC.User)
	require.Equal(t, "/app", gotC.Cwd)
	require.Equal(t, 16, gotC.Fork)
	require.Equal(t, []string{"8080:8080"}, gotC.Ports)

	// Verify actual files inside C's disk image.
	diskC, err := imgStore.DiskPath("top-c:v1")
	require.NoError(t, err)
	outApp, err := exec.Command(tool, "cat", diskC, "/etc/app.conf").Output()
	require.NoError(t, err)
	require.Equal(t, "v=3\n", string(outApp))
	outExtra, err := exec.Command(tool, "cat", diskC, "/etc/extra.conf").Output()
	require.NoError(t, err)
	require.Equal(t, "extra=yes\n", string(outExtra))
	outPy, err := exec.Command(tool, "cat", diskC, "/app.py").Output()
	require.NoError(t, err)
	require.Equal(t, "print('hi')\n", string(outPy))

	// Platform mismatch against base is refused cleanly.
	otherPlat := "linux/arm64"
	if plat == "linux/arm64" {
		otherPlat = "linux/amd64"
	}
	_, err = client.ImageBuild(ctx, api.BuildParams{
		Name:      "bad-plat",
		Tag:       "v1",
		Platform:  otherPlat,
		BaseImage: resA.DiskDigest,
		Kernel:    image.KernelJerboa,
	}, makeContextTar(t, nil))
	require.ErrorContains(t, err, "conflicts with requested")

	// Non-digest BaseImage is refused.
	_, err = client.ImageBuild(ctx, api.BuildParams{
		Name:      "bad-ref",
		Tag:       "v1",
		Platform:  plat,
		BaseImage: "base-a:v1",
		Kernel:    image.KernelJerboa,
	}, makeContextTar(t, nil))
	require.ErrorContains(t, err, "must be a sha256 digest")

	// A program binary supplied on a from build is validated against the target platform.
	_, err = client.ImageBuild(ctx, api.BuildParams{
		Name:        "bad-elf",
		Tag:         "v1",
		Platform:    plat,
		BaseImage:   resA.DiskDigest,
		Program:     ".jerboa-program",
		ProgramPath: "usr/bin/bad",
		Kernel:      image.KernelJerboa,
	}, makeContextTar(t, map[string][]byte{
		".jerboa-program": []byte("not-an-elf-binary"),
	}))
	require.Error(t, err)

	_ = json.Valid(nil)
}
