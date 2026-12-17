//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/imageconfig"
	"github.com/AitorConS/jerboa/internal/vm"
)

// treeBurrow is a burrow whose image IMG is the tree at IMG.d: `cat` prints
// a file of it, and `mkfs IMG --from DIR` copies DIR to IMG.d and writes the
// Burrow magic to IMG.
func treeBurrow(ctx context.Context, args ...string) *exec.Cmd {
	switch {
	case len(args) == 3 && args[0] == "cat":
		return exec.CommandContext(ctx, "sh", "-c",
			`if [ -f "$0.d$1" ]; then cat "$0.d$1"; else echo "burrow: $1: no such file or directory" >&2; exit 1; fi`, args[1], args[2])
	case len(args) >= 2 && args[0] == "mkfs":
		script := `img=$1; shift; printf BURROWFS > "$img"; ` +
			`while [ $# -gt 0 ]; do if [ "$1" = --from ]; then cp -R "$2" "$img.d"; fi; shift; done`
		return exec.CommandContext(ctx, "sh", append([]string{"-c", script, "burrow"}, args[1:]...)...)
	}
	return exec.CommandContext(ctx, "false")
}

// templatedImage writes an image with templates as treeBurrow reads it and
// returns the path of its disk.
func templatedImage(t *testing.T, spec *imageconfig.Spec, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	disk := filepath.Join(dir, "app.img")
	tree := disk + ".d"
	for g, content := range files {
		p := filepath.Join(tree, filepath.FromSlash(g))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	_, err := imageconfig.Stage(tree, spec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(disk, []byte("BURROWFS"), 0o600))
	return disk
}

func strp(s string) *string { return &s }

func templatesEnv(t *testing.T) (*faultEnv, string) {
	t.Helper()
	e := newFaultEnv(t)
	e.s.burrow = treeBurrow
	e.s.paths.DataDir = t.TempDir()
	disk := templatedImage(t, &imageconfig.Spec{
		Version: imageconfig.SpecVersion,
		Files:   []string{"/etc/app/app.conf"},
		Vars: map[string]imageconfig.Var{
			"PORT":     {Default: strp("80")},
			"PASSWORD": {Required: true, Secret: true},
		},
	}, map[string]string{"/etc/app/app.conf": "port ${PORT}\npassword ${PASSWORD}\n"})
	return e, disk
}

// configVolumes lists the configuration volumes the daemon keeps.
func configVolumes(t *testing.T, s *Server) []string {
	t.Helper()
	entries, err := os.ReadDir(s.configVolumesRoot())
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A run renders the image's templates with its environment onto a volume
// of the VM's own, mounted read-only where the image's links lead; the
// secret is in the rendered file and nowhere the daemon shows or keeps.
func TestTemplates_RunRendersTheConfiguration(t *testing.T) {
	e, disk := templatesEnv(t)
	const secret = "correct-horse-battery-staple"
	info, rpcErr := e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PORT=8080", "PASSWORD=" + secret, "OTHER=1"}})
	require.Nil(t, rpcErr)

	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"PORT=8080", "OTHER=1"}, v.Cfg.Env, "the secret is not in the VM's environment")
	require.Equal(t, []string{"the image does not declare OTHER: it reaches only the program's environment, not the image's configuration files or database initialization"}, info.Notices)
	mount, ok := e.s.configVolumeOf(v)
	require.True(t, ok)
	require.Equal(t, imageconfig.ConfigDir, mount.GuestPath)
	require.True(t, mount.ReadOnly)

	rendered, err := os.ReadFile(filepath.Join(mount.DiskPath+".d", "etc", "app", "app.conf"))
	require.NoError(t, err)
	require.Equal(t, "port 8080\npassword "+secret+"\n", string(rendered))
	st, err := os.Stat(mount.DiskPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	_, err = os.Stat(filepath.Join(filepath.Dir(mount.DiskPath), "tree"))
	require.True(t, os.IsNotExist(err), "the rendered files are not left beside the disk")

	// Neither inspect nor the VM's record shows it.
	inspected, rpcErr := e.call("VM.Inspect", api.IDParams{ID: info.ID})
	require.Nil(t, rpcErr)
	shown, err := json.Marshal(inspected)
	require.NoError(t, err)
	require.NotContains(t, string(shown), secret)
	record, err := json.Marshal(v.Cfg)
	require.NoError(t, err)
	require.NotContains(t, string(record), secret)

	// Removing the VM removes its configuration.
	require.NoError(t, e.mgr.Stop(context.Background(), info.ID))
	require.NoError(t, e.s.removeVM(context.Background(), info.ID))
	require.Empty(t, configVolumes(t, e.s))
}

func TestTemplates_Refusals(t *testing.T) {
	e, disk := templatesEnv(t)
	_, rpcErr := e.run(api.RunParams{Name: "app", ImagePath: disk})
	requireRPCError(t, rpcErr, -32602, "the image requires PASSWORD")

	_, rpcErr = e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PASSWORD=two\nlines"}})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "PASSWORD")
	require.NotContains(t, rpcErr.Message, "two")

	_, err := e.vols.Create("v", 1<<20)
	require.NoError(t, err)
	_, rpcErr = e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PASSWORD=x"}, Volumes: []api.VolumeMountSpec{{Name: "v", GuestPath: "/.jerboa/config"}}})
	requireRPCError(t, rpcErr, -32602, "Jerboa keeps /.jerboa")
	// A live folder may not cover it either, however the path is spelled.
	for _, g := range []string{"/.jerboa", "/.jerboa/config", "/.jerboa/", "//.jerboa/config/../config"} {
		_, rpcErr = e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PASSWORD=x"}, SharedFolders: []api.SharedFolderSpec{{HostPath: t.TempDir(), GuestPath: g}}})
		requireRPCError(t, rpcErr, -32602, "a folder cannot be shared at "+g+": Jerboa keeps /.jerboa")
	}
	require.Empty(t, configVolumes(t, e.s), "a refused run leaves no configuration behind")
	require.Empty(t, e.mgr.List())
}

// A run that renders its configuration and then fails leaves none of it.
func TestTemplates_FailedRunLeavesNothing(t *testing.T) {
	e, disk := templatesEnv(t)
	e.mgr.CreateFn = func(context.Context, vm.Config) (*vm.VM, error) { return nil, errInjected }
	_, rpcErr := e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PASSWORD=x"}})
	requireRPCError(t, rpcErr, -32000, errInjected.Error())
	require.Empty(t, configVolumes(t, e.s))

	e.mgr.CreateFn = nil
	e.failStart()
	_, rpcErr = e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PASSWORD=x"}})
	require.NotNil(t, rpcErr)
	require.Empty(t, configVolumes(t, e.s))
}

// A configuration volume no VM mounts, such as one a crash left between
// rendering it and registering its VM, goes when the daemon starts; the
// others stay.
func TestTemplates_SweepKeepsWhatVMsMount(t *testing.T) {
	e, disk := templatesEnv(t)
	info, rpcErr := e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"PASSWORD=x"}})
	require.Nil(t, rpcErr)
	stray := filepath.Join(e.s.configVolumesRoot(), configVolumePrefix+"000000000000")
	require.NoError(t, os.MkdirAll(stray, 0o700))
	other := filepath.Join(e.s.configVolumesRoot(), "not-ours")
	require.NoError(t, os.MkdirAll(other, 0o700))

	e.s.sweepConfigVolumes()
	left := configVolumes(t, e.s)
	require.Len(t, left, 2)
	require.Contains(t, left, "not-ours")
	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	mount, ok := e.s.configVolumeOf(v)
	require.True(t, ok)
	require.Contains(t, left, filepath.Base(filepath.Dir(mount.DiskPath)))
}

// An image without templates, or a disk that is not Burrow, runs as it
// always has: no configuration volume, the environment untouched.
func TestTemplates_ImageWithoutTemplates(t *testing.T) {
	e := newFaultEnv(t)
	e.s.burrow = treeBurrow
	e.s.paths.DataDir = t.TempDir()
	disk := filepath.Join(t.TempDir(), "plain.img")
	require.NoError(t, os.WriteFile(disk, []byte("BURROWFS"), 0o600))
	info, rpcErr := e.run(api.RunParams{Name: "plain", ImagePath: disk, Env: []string{"PASSWORD=x"}})
	require.Nil(t, rpcErr)
	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"PASSWORD=x"}, v.Cfg.Env)
	require.Empty(t, v.Cfg.Volumes)
	// The run says the variable configures nothing in the image, and
	// inspect does not show a value whose name says it is a credential.
	require.Len(t, info.Notices, 1)
	require.Contains(t, info.Notices[0], "the image declares no configuration variables")
	require.Contains(t, info.Notices[0], "PASSWORD reaches only the program's environment")
	inspected, rpcErr := e.call("VM.Inspect", api.IDParams{ID: info.ID})
	require.Nil(t, rpcErr)
	shown, err := json.Marshal(inspected)
	require.NoError(t, err)
	require.Contains(t, string(shown), `"PASSWORD=****"`)
	require.True(t, strings.HasPrefix(string(mustRead(t, disk)), "BURROWFS"))
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	return data
}

// A disk the daemon cannot read as an image says nothing about what it
// declares: no notice.
func TestTemplates_UnreadableImageHasNoNotice(t *testing.T) {
	e := newFaultEnv(t)
	e.s.paths.DataDir = t.TempDir()
	disk := filepath.Join(t.TempDir(), "raw.img")
	require.NoError(t, os.WriteFile(disk, []byte("not burrow"), 0o600))
	info, rpcErr := e.run(api.RunParams{Name: "raw", ImagePath: disk, Env: []string{"A=1"}})
	require.Nil(t, rpcErr)
	require.Empty(t, info.Notices)
}

// A non-secret variable takes spaces, and a multiline one line breaks: the
// first stays in the program's environment, the second reaches only the
// rendered files, as the environment cannot carry a line break.
func TestTemplates_ValuesWithSpacesAndLineBreaks(t *testing.T) {
	e := newFaultEnv(t)
	e.s.burrow = treeBurrow
	e.s.paths.DataDir = t.TempDir()
	disk := templatedImage(t, &imageconfig.Spec{
		Version: imageconfig.SpecVersion,
		Files:   []string{"/etc/app/app.conf"},
		Vars: map[string]imageconfig.Var{
			"NAMES": {Default: strp("a.test")},
			"MOTD":  {Default: strp(""), Multiline: true},
		},
	}, map[string]string{"/etc/app/app.conf": "server_name ${NAMES};\n${MOTD}\n"})
	info, rpcErr := e.run(api.RunParams{Name: "app", ImagePath: disk, Env: []string{"NAMES=a.test b.test", "MOTD=one\ntwo"}})
	require.Nil(t, rpcErr)
	require.Empty(t, info.Notices)
	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"NAMES=a.test b.test"}, v.Cfg.Env)
	mount, ok := e.s.configVolumeOf(v)
	require.True(t, ok)
	rendered, err := os.ReadFile(filepath.Join(mount.DiskPath+".d", "etc", "app", "app.conf"))
	require.NoError(t, err)
	require.Equal(t, "server_name a.test b.test;\none\ntwo\n", string(rendered))
}

// A registry image that was never pulled is named as such, not as a path
// that must be absolute (v0.1.2 with run --pull never).
func TestRunUnpulledImageSaysPullIt(t *testing.T) {
	e := newFaultEnv(t)
	_, rpcErr := e.run(api.RunParams{Image: "jerboa/redis:7.2.16"})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "image jerboa/redis:7.2.16 is not in the local image store: pull it first")
	require.NotContains(t, rpcErr.Message, "absolute")
}
