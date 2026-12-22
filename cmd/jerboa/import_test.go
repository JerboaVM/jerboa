package main

import (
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
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

func TestImportCmd_Validation(t *testing.T) {
	ep := "unix:///nonexistent.sock"
	verbose := false
	run := func(args ...string) error {
		cmd := newImportCmd(&ep, &verbose)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		return cmd.Execute()
	}

	require.ErrorContains(t, run("redis:7"), "--name is required")
	require.ErrorContains(t, run("redis:7", "--name", "BAD_NAME!"), "import:")
	require.ErrorContains(t, run("redis:7", "--name", "redis", "--platform", "windows/amd64"), "platform")
	require.ErrorContains(t, run("redis:7", "--name", "redis", "--env", "NO_EQUALS"), "KEY=VALUE")
	require.ErrorContains(t, run("redis:7", "--name", "redis", "--fork", "1"), "program.fork")
	require.ErrorContains(t, run("redis:7", "--name", "redis", "--publish", "badport"), "host:guest")

	name, tag := splitImageNameTag("myimg:v2", "latest", false)
	require.Equal(t, "myimg", name)
	require.Equal(t, "v2", tag)

	name, tag = splitImageNameTag("myimg:v2", "v3", true)
	require.Equal(t, "myimg", name)
	require.Equal(t, "v3", tag)

	name, tag = splitImageNameTag("localhost:5000/myimg", "latest", false)
	require.Equal(t, "localhost:5000/myimg", name)
	require.Equal(t, "latest", tag)

	name, tag = splitImageNameTag("localhost:5000/myimg:v4", "latest", false)
	require.Equal(t, "localhost:5000/myimg", name)
	require.Equal(t, "v4", tag)
}

func TestMergeImportConfig(t *testing.T) {
	cfg := &pkg.DockerImageConfig{
		Entrypoint: []string{"/usr/local/bin/redis-server"},
		Cmd:        []string{"--appendonly", "yes"},
		Env:        []string{"REDIS_VERSION=7.4", "PATH=/usr/local/bin:/usr/bin", "POSTGRES_PASSWORD=topsecret", "API_TOKEN=tok123", "BAD\x00KEY=skip"},
		WorkingDir: "/data",
	}
	derived := cfg.ProgramArgs()
	// Secret-looking Docker ENV keys are skipped by default unless explicitly set via --env or --import-secret-env.
	args, env, keys, skipped, cwd := mergeImportConfig(cfg, true, derived, nil, false, map[string]string{"REDIS_VERSION": "custom", "EXTRA": "1"}, "", false)
	require.Equal(t, []string{"--appendonly", "yes"}, args)
	require.Equal(t, map[string]string{"REDIS_VERSION": "custom", "PATH": "/usr/local/bin:/usr/bin", "EXTRA": "1"}, env)
	require.Equal(t, []string{"PATH", "REDIS_VERSION"}, keys)
	require.Equal(t, []string{"API_TOKEN", "POSTGRES_PASSWORD"}, skipped)
	require.Equal(t, "/data", cwd)

	// Opt-in --import-secret-env retains them.
	_, envAll, _, skippedAll, _ := mergeImportConfig(cfg, true, derived, nil, false, nil, "", true)
	require.Empty(t, skippedAll)
	require.Equal(t, "topsecret", envAll["POSTGRES_PASSWORD"])
	require.Equal(t, "tok123", envAll["API_TOKEN"])

	// Explicit --arg overrides Docker Cmd args; explicit --cwd overrides WORKDIR.
	args, _, _, _, cwd = mergeImportConfig(cfg, true, derived, []string{"--port", "6380"}, true, nil, "/srv", false)
	require.Equal(t, []string{"--port", "6380"}, args)
	require.Equal(t, "/srv", cwd)
}

func TestVolumeCmd_CreateAndSeedFromImageEndToEnd(t *testing.T) {
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	burrowRun := func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}
	if runtime.GOOS == "windows" && !image.BurrowSupportsTar(context.Background(), burrowRun) {
		t.Skip("Windows volume seed from image requires burrow with export/--from-tar")
	}

	dir := t.TempDir()
	imgStore, err := image.NewStore(filepath.Join(dir, "images"))
	require.NoError(t, err)
	volStore, err := volume.NewStore(filepath.Join(dir, "volumes"))
	require.NoError(t, err)
	endpoint := "unix://" + filepath.Join(dir, "j.sock")
	srv, err := apiserver.NewServer(vm.NewMockManager(), nil, endpoint, nil, "test")
	require.NoError(t, err)
	srv.SetImageStore(imgStore)
	srv.SetVolumeStore(volStore)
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

	// Build a local database image with /var/lib/mysql/ibdata1 using raw + [[copy]].
	proj := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(proj, "root", "usr", "sbin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(proj, "root", "var", "lib", "mysql"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(proj, "root", "usr", "sbin", "mysqld"), makeStaticELF(arch), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(proj, "root", "var", "lib", "mysql", "ibdata1"), []byte("mysql-init"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(proj, "unikernel.toml"), []byte(`
[build]
lang = "raw"

[[copy]]
src = "root"
dst = "/"

[program]
path = "/usr/sbin/mysqld"
`), 0o644))

	verbose := false
	ep := endpoint
	bCmd := newBuildCmd(&ep, &verbose)
	bCmd.SetOut(&bytes.Buffer{})
	bCmd.SetErr(&bytes.Buffer{})
	bCmd.SetArgs([]string{proj, "--name", "mysql-local", "--tag", "8.4", "--no-preflight"})
	require.NoError(t, bCmd.ExecuteContext(ctx))

	// 1. `jerboa volume create --seed-image ... --src /var/lib/mysql`
	storePath := filepath.Join(dir, "legacy")
	outFmt := "table"
	vCmd := newVolumeCmd(&ep, &storePath, &outFmt, &verbose)
	var vOut, vErr bytes.Buffer
	vCmd.SetOut(&vOut)
	vCmd.SetErr(&vErr)
	vCmd.SetArgs([]string{"create", "mysqldata", "--size", "32M", "--seed-image", "mysql-local:8.4", "--src", "/var/lib/mysql"})
	require.NoError(t, vCmd.ExecuteContext(ctx), "volume create output: %s %s", vOut.String(), vErr.String())

	client, err := api.DialWithToken(endpoint, "")
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	vol, err := client.VolumeGet(ctx, "mysqldata")
	require.NoError(t, err)
	got, err := exec.Command(tool, "cat", vol.DiskPath, "/ibdata1").Output()
	require.NoError(t, err)
	require.Equal(t, "mysql-init", string(got))

	// 2. `jerboa volume seed --image ... --src /var/lib/mysql` on an existing volume.
	_, err = client.VolumeCreate(ctx, "mysqldata2", 32<<20)
	require.NoError(t, err)
	vCmd2 := newVolumeCmd(&ep, &storePath, &outFmt, &verbose)
	vCmd2.SetOut(&bytes.Buffer{})
	vCmd2.SetErr(&bytes.Buffer{})
	vCmd2.SetArgs([]string{"seed", "mysqldata2", "--image", "mysql-local:8.4", "--src", "/var/lib/mysql"})
	require.NoError(t, vCmd2.ExecuteContext(ctx))

	vol2, err := client.VolumeGet(ctx, "mysqldata2")
	require.NoError(t, err)
	got2, err := exec.Command(tool, "cat", vol2.DiskPath, "/ibdata1").Output()
	require.NoError(t, err)
	require.Equal(t, "mysql-init", string(got2))

	// 3. Mutually exclusive sources are rejected cleanly.
	vCmd3 := newVolumeCmd(&ep, &storePath, &outFmt, &verbose)
	vCmd3.SetOut(&bytes.Buffer{})
	vCmd3.SetErr(&bytes.Buffer{})
	vCmd3.SetArgs([]string{"seed", "mysqldata2", "--image", "mysql-local:8.4", "--from-dir", proj})
	require.ErrorContains(t, vCmd3.ExecuteContext(ctx), "mutually exclusive")

	// 4. Failed `volume create --seed-image` rolls back the newly created volume.
	vCmdFail := newVolumeCmd(&ep, &storePath, &outFmt, &verbose)
	vCmdFail.SetOut(&bytes.Buffer{})
	vCmdFail.SetErr(&bytes.Buffer{})
	vCmdFail.SetArgs([]string{"create", "mysqldata-fail", "--size", "32M", "--seed-image", "mysql-local:8.4", "--src", "/does-not-exist"})
	require.Error(t, vCmdFail.ExecuteContext(ctx))
	_, err = client.VolumeGet(ctx, "mysqldata-fail")
	require.Error(t, err, "unseeded volume must be removed after --seed-image failure")
}
