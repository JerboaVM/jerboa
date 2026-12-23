package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/builder"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/vm"
)

func TestCollectCopyFiles_FileDirAndSymlinkContainment(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("nope"), 0o644))

	proj := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(proj, "config.json"), []byte(`{"ok":true}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(proj, "assets", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(proj, "assets", "a.txt"), []byte("a"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(proj, "assets", "sub", "b.txt"), []byte("b"), 0o644))

	// Valid file + directory copies.
	files, err := collectCopyFiles(proj, []builder.CopyConfig{
		{Src: "config.json", Dst: "/etc/miapp/config.json"},
		{Src: "assets", Dst: "/srv/assets"},
	})
	require.NoError(t, err)
	guests := map[string]bool{}
	for _, f := range files {
		guests[f.GuestPath] = true
		require.True(t, f.FromContext)
	}
	require.True(t, guests["etc/miapp/config.json"])
	require.True(t, guests["srv/assets/a.txt"])
	require.True(t, guests["srv/assets/sub/b.txt"])

	// Copying a directory to "/" places its children at the image root.
	rootFiles, err := collectCopyFiles(proj, []builder.CopyConfig{
		{Src: "assets", Dst: "/"},
	})
	require.NoError(t, err)
	rootGuests := map[string]bool{}
	for _, f := range rootFiles {
		rootGuests[f.GuestPath] = true
	}
	require.True(t, rootGuests["a.txt"])
	require.True(t, rootGuests["sub/b.txt"])

	// Copying a single file directly to "/" is rejected.
	_, err = collectCopyFiles(proj, []builder.CopyConfig{
		{Src: "config.json", Dst: "/"},
	})
	require.ErrorContains(t, err, "cannot copy file to /")

	// Traversal via .. is rejected.
	_, err = collectCopyFiles(proj, []builder.CopyConfig{
		{Src: "../secret.txt", Dst: "/etc/secret.txt"},
	})
	require.ErrorContains(t, err, "must not escape")

	if runtime.GOOS != "windows" {
		// Internal symlink staying within project is allowed.
		require.NoError(t, os.Symlink("config.json", filepath.Join(proj, "link-in.json")))
		inFiles, err := collectCopyFiles(proj, []builder.CopyConfig{
			{Src: "link-in.json", Dst: "/etc/in.json"},
		})
		require.NoError(t, err)
		require.Len(t, inFiles, 1)
		require.Equal(t, "etc/in.json", inFiles[0].GuestPath)

		// Direct symlink escaping project root is refused.
		require.NoError(t, os.Symlink(secret, filepath.Join(proj, "escape.txt")))
		_, err = collectCopyFiles(proj, []builder.CopyConfig{
			{Src: "escape.txt", Dst: "/etc/escape.txt"},
		})
		require.ErrorContains(t, err, "outside the project root")

		// Nested symlink inside a copied directory escaping project root is refused.
		require.NoError(t, os.Symlink(secret, filepath.Join(proj, "assets", "nested-escape.txt")))
		_, err = collectCopyFiles(proj, []builder.CopyConfig{
			{Src: "assets", Dst: "/srv/assets"},
		})
		require.ErrorContains(t, err, "outside the project root")
	}
}

func makeStaticELF(arch string) []byte {
	buf := make([]byte, 128)
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = 2
	buf[5] = 1
	buf[6] = 1
	binary.LittleEndian.PutUint16(buf[16:18], 2)
	machine := uint16(62)
	if arch == "arm64" {
		machine = 183
	}
	binary.LittleEndian.PutUint16(buf[18:20], machine)
	binary.LittleEndian.PutUint32(buf[20:24], 1)
	binary.LittleEndian.PutUint64(buf[32:40], 64)
	binary.LittleEndian.PutUint16(buf[52:54], 64)
	binary.LittleEndian.PutUint16(buf[54:56], 56)
	binary.LittleEndian.PutUint16(buf[56:58], 1)
	binary.LittleEndian.PutUint32(buf[64:68], 1)
	return buf
}

// TestBuildCmd_RawCopyAndFromEndToEnd exercises `jerboa build` end-to-end
// against an in-process apiserver + real burrow:
//  1. raw build from scratch using [[copy]] (no pkgs!)
//  2. derived build using `from` + [[copy]] + [env] (inheriting program, args,
//     user, cwd, fork, memory, cpus, ports and recording Base in manifest & SBOM)
//  3. CLI `--from` overriding unikernel.toml
//  4. refusal of combining `from` with `--pkg`
func TestBuildCmd_RawCopyAndFromEndToEnd(t *testing.T) {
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
	endpoint := "unix://" + filepath.Join(dir, "j.sock")
	srv, err := apiserver.NewServer(vm.NewMockManager(), nil, endpoint, nil, "test")
	require.NoError(t, err)
	srv.SetImageStore(imgStore)
	srv.EnableBurrow(burrowRun)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	require.Eventually(t, func() bool {
		c, dialErr := api.DialWithToken(endpoint, "")
		if dialErr != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 2*time.Second, 10*time.Millisecond)

	arch := "amd64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}

	// 1. Raw base image built purely from [[copy]] with no packages.
	baseProj := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(baseProj, "rootfs", "usr", "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseProj, "rootfs", "usr", "bin", "srv"), makeStaticELF(arch), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseProj, "unikernel.toml"), []byte(`
[build]
lang = "raw"

[[copy]]
src = "rootfs"
dst = "/"

[program]
name = "rawsrv"
version = "1.2.3"
path = "/usr/bin/srv"
args = ["--serve"]
user = "999:998"
cwd = "/srv"
fork = 8

[env]
BASE_ENV = "yes"

[run]
memory = "512M"
cpus = 2
ports = ["8080:8080"]
`), 0o644))

	runBuild := func(args ...string) (string, error) {
		verbose := false
		ep := endpoint
		cmd := newBuildCmd(&ep, &verbose)
		var out, errBuf bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		return out.String() + errBuf.String(), err
	}

	out, err := runBuild(baseProj, "--name", "rawbase", "--tag", "v1", "--no-preflight")
	require.NoError(t, err, "rawbase build output: %s", out)

	client, err := api.DialWithToken(endpoint, "")
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	baseImg, err := client.ImageGetWithKernel(ctx, "rawbase:v1")
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/srv", baseImg.Program)
	baseSBOM, err := client.ImageSBOM(ctx, "rawbase:v1")
	require.NoError(t, err)
	require.Contains(t, string(baseSBOM), "pkg:generic/rawsrv@1.2.3")

	// 2. Derived image using `from = "rawbase:v1"` + [[copy]] + [env] (no [build] lang!).
	appProj := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(appProj, "config.json"), []byte(`{"env":"prod"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(appProj, "unikernel.toml"), []byte(`
from = "rawbase:v1"

[[copy]]
src = "config.json"
dst = "/etc/miapp/config.json"

[env]
APP_ENV = "prod"
`), 0o644))

	out, err = runBuild(appProj, "--name", "myapp", "--tag", "v1")
	require.NoError(t, err, "myapp build output: %s", out)

	appImg, err := client.ImageGetWithKernel(ctx, "myapp:v1")
	require.NoError(t, err)
	require.NotNil(t, appImg.Base)
	require.Equal(t, "rawbase:v1", appImg.Base.Ref)
	require.Equal(t, baseImg.DiskDigest, appImg.Base.DiskDigest)
	require.Equal(t, "/usr/bin/srv", appImg.Program)
	require.Equal(t, []string{"--serve"}, appImg.Args)
	require.Equal(t, "999:998", appImg.User)
	require.Equal(t, "/srv", appImg.Cwd)
	require.Equal(t, 8, appImg.Fork)
	require.Equal(t, "512M", appImg.Memory)
	require.Equal(t, 2, appImg.CPUs)
	require.Equal(t, []string{"8080:8080"}, appImg.Ports)
	require.Contains(t, appImg.Env, "BASE_ENV=yes")
	require.Contains(t, appImg.Env, "APP_ENV=prod")

	// Verify copied config landed inside the built disk image.
	diskPath, err := imgStore.DiskPath("myapp:v1")
	require.NoError(t, err)
	gotCfg, err := exec.Command(tool, "cat", diskPath, "/etc/miapp/config.json").Output()
	require.NoError(t, err)
	require.JSONEq(t, `{"env":"prod"}`, string(gotCfg))

	// Verify SBOM records the base image digest.
	rawSBOM, err := client.ImageSBOM(ctx, "myapp:v1")
	require.NoError(t, err)
	require.True(t, json.Valid(rawSBOM))
	require.Contains(t, string(rawSBOM), baseImg.DiskDigest)

	// 3. CLI --from overrides unikernel.toml (e.g. pointing at myapp:v1).
	out, err = runBuild(appProj, "--from", "myapp:v1", "--name", "myapp", "--tag", "v2")
	require.NoError(t, err, "myapp v2 output: %s", out)
	appV2, err := client.ImageGetWithKernel(ctx, "myapp:v2")
	require.NoError(t, err)
	require.NotNil(t, appV2.Base)
	require.Equal(t, appImg.DiskDigest, appV2.Base.DiskDigest)

	// 4. Removed --pkg flag returns a migration error pointing to from/--from.
	_, err = runBuild(appProj, "--name", "bad", "--pkg", "node:20")
	require.ErrorContains(t, err, "were removed")

	// 5. Explicit empty args = [], ports = [] and fork = 0 clear inherited values.
	clearProj := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(clearProj, "unikernel.toml"), []byte(`
from = "rawbase:v1"

[program]
args = []
fork = 0

[run]
ports = []
`), 0o644))
	out, err = runBuild(clearProj, "--name", "cleared", "--tag", "v1")
	require.NoError(t, err, "cleared build output: %s", out)
	clearedImg, err := client.ImageGetWithKernel(ctx, "cleared:v1")
	require.NoError(t, err)
	require.Empty(t, clearedImg.Args)
	require.Empty(t, clearedImg.Ports)
	require.Equal(t, 0, clearedImg.Fork)

	// 6. CLI --port overrides [run] ports from unikernel.toml and inherited base ports.
	portProj := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(portProj, "unikernel.toml"), []byte(`
from = "rawbase:v1"

[run]
ports = ["8080:8080"]
`), 0o644))
	out, err = runBuild(portProj, "--name", "portov", "--tag", "v1", "--port", "9090")
	require.NoError(t, err, "port override build output: %s", out)
	portImg, err := client.ImageGetWithKernel(ctx, "portov:v1")
	require.NoError(t, err)
	require.Equal(t, []string{"9090:9090"}, portImg.Ports)

	_, err = runBuild(portProj, "--name", "badport", "--port", "0")
	require.ErrorContains(t, err, "--port must be between 1 and 65535")
	_, err = runBuild(portProj, "--name", "badpm", "--package-manager", "deno")
	require.ErrorContains(t, err, "unsupported Node package manager")
}
