//go:build linux || darwin

package builder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// isolatedCaches points the user cache directory and the user's cargo home
// at fresh directories and returns the home.
func isolatedCaches(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("CARGO_HOME", "")
	return home
}

// The profile names each writable directory as given, already resolved,
// and keeps its entry from being removed, renamed or replaced.
func TestSeatbeltProfileKeepsWritableDirsInPlace(t *testing.T) {
	root := t.TempDir()
	elsewhere := filepath.Join(root, "home")
	require.NoError(t, os.Mkdir(elsewhere, 0o755))
	link := filepath.Join(root, "cache")
	require.NoError(t, os.Symlink(elsewhere, link))

	st := Step{Dir: "/src/app", Writable: []string{link}}
	p := seatbeltProfile(st, nil, []string{"/tmp/step"}, nil)
	require.Contains(t, p, `(subpath "`+link+`")`)
	require.NotContains(t, p, elsewhere, "the profile must not resolve a writable directory again")
	allow := strings.Index(p, "(allow file-write*")
	for _, d := range []string{"/src/app", link, "/tmp/step"} {
		deny := `(deny file-write-unlink file-write-create (literal "` + d + `"))`
		require.Contains(t, p, deny)
		require.Greater(t, strings.Index(p, deny), allow, "the deny must come after the allow it overrides")
	}
	git := `(deny file-write* (subpath "/src/app/.git"))`
	require.Contains(t, p, git)
	require.Greater(t, strings.Index(p, git), allow)
}

func TestBwrapArgsKeepGitMetadataReadOnly(t *testing.T) {
	dir := t.TempDir()
	line := strings.Join(bwrapArgs("bwrap", Step{Dir: dir}, nil, nil, nil, "sh", nil), " ")
	require.NotContains(t, line, ".git", "nothing to bind when the project has no .git")

	git := filepath.Join(dir, ".git")
	require.NoError(t, os.WriteFile(git, []byte("gitdir: /elsewhere\n"), 0o600))
	line = strings.Join(bwrapArgs("bwrap", Step{Dir: dir}, nil, nil, nil, "sh", nil), " ")
	require.Contains(t, line, "--ro-bind "+git+" "+git)
	require.Greater(t, strings.Index(line, "--ro-bind "+git), strings.Index(line, "--bind "+dir+" "+dir), "bound over the project")
}

// A project replaced after the build started fails the next step.
func TestPinnedProjectThatChangesFailsTheStep(t *testing.T) {
	isolatedCaches(t)
	root := t.TempDir()
	project := filepath.Join(root, "app")
	fakeHome := filepath.Join(root, "home")
	require.NoError(t, os.Mkdir(project, 0o755))
	require.NoError(t, os.Mkdir(fakeHome, 0o755))
	sb, err := Sandbox{}.PinProject(project)
	require.NoError(t, err)
	_, err = sb.pins.check(project)
	require.NoError(t, err)

	// Moved away and a link left in its place.
	require.NoError(t, os.Rename(project, project+".moved"))
	require.NoError(t, os.Symlink(fakeHome, project))
	_, err = sb.pins.check(project)
	require.ErrorContains(t, err, "did a build step replace it?")
	_, _, err = sb.Command(t.Context(), Step{Dir: project, Env: []string{}}, "true")
	require.ErrorContains(t, err, "did a build step replace it?")

	// Or a new directory at the same path.
	require.NoError(t, os.Remove(project))
	require.NoError(t, os.Mkdir(project, 0o755))
	_, err = sb.pins.check(project)
	require.ErrorContains(t, err, "did a build step replace it?")
}

// A project reached through a link stays usable: the link is not what
// changes.
func TestPinnedProjectThroughALink(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "app")
	require.NoError(t, os.Mkdir(project, 0o755))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(project, link))
	sb, err := Sandbox{}.PinProject(link)
	require.NoError(t, err)
	real, err := sb.pins.check(link)
	require.NoError(t, err)
	require.Equal(t, realPath(project), real)
}

// A cache directory replaced by a link is refused before anything is
// written through it.
func TestToolCachesRefuseALinkInACachesPlace(t *testing.T) {
	home := isolatedCaches(t)
	cargo := filepath.Join(home, ".cargo")
	require.NoError(t, os.MkdirAll(cargo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cargo, "config.toml"), []byte("[net]\n"), 0o600))
	project := t.TempDir()
	cargoHome := toolCacheVars(t, project)["CARGO_HOME"]

	fakeHome := t.TempDir()
	require.NoError(t, os.RemoveAll(cargoHome))
	require.NoError(t, os.Symlink(fakeHome, cargoHome))
	_, _, err := toolCaches(project)
	require.ErrorContains(t, err, "is not a directory")
	entries, err := os.ReadDir(fakeHome)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing is written through the link")

	// The same for the project's cache base.
	require.NoError(t, os.Remove(cargoHome))
	base := filepath.Dir(cargoHome)
	require.NoError(t, os.RemoveAll(base))
	require.NoError(t, os.Symlink(fakeHome, base))
	_, _, err = toolCaches(project)
	require.ErrorContains(t, err, "is not a directory")
	entries, err = os.ReadDir(fakeHome)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// The user's cargo files replace a link left at their name instead of
// being written through it.
func TestCopyCargoConfigReplacesALink(t *testing.T) {
	src := t.TempDir()
	t.Setenv("CARGO_HOME", src)
	require.NoError(t, os.WriteFile(filepath.Join(src, "credentials.toml"), []byte("token"), 0o600))
	dst := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("mine"), 0o600))
	require.NoError(t, os.Symlink(victim, filepath.Join(dst, "credentials.toml")))
	require.NoError(t, os.Symlink(victim, filepath.Join(dst, "config.toml")))

	copyCargoConfig(dst)
	data, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "mine", string(data))
	info, err := os.Lstat(filepath.Join(dst, "credentials.toml"))
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NoFileExists(t, filepath.Join(dst, "config.toml"), "the user has no config.toml")
	require.FileExists(t, victim)
}

// Copied registry credentials do not outlive the step.
func TestSandboxRemovesCopiedCargoCredentials(t *testing.T) {
	src := t.TempDir()
	isolatedCaches(t)
	t.Setenv("CARGO_HOME", src)
	require.NoError(t, os.WriteFile(filepath.Join(src, "credentials.toml"), []byte("token"), 0o600))
	project := t.TempDir()
	cmd, done, err := Sandbox{}.Command(t.Context(), Step{Dir: project, Env: []string{}}, "true")
	require.NoError(t, err)
	var cargoHome string
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "CARGO_HOME="); ok {
			cargoHome = v
		}
	}
	require.FileExists(t, filepath.Join(cargoHome, "credentials.toml"), "the step sees the user's credentials")
	done()
	require.NoFileExists(t, filepath.Join(cargoHome, "credentials.toml"))
}

// Clang's module cache is the project's own, not the per-user one.
func TestToolCachesGiveClangAModuleCache(t *testing.T) {
	isolatedCaches(t)
	project := t.TempDir()
	vars := toolCacheVars(t, project)
	base, err := projectCacheDir(project)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(base, "clang-modules"), vars["CLANG_MODULE_CACHE_PATH"])
}

// A step that does not start leaves no copied credentials behind either.
func TestSandboxRemovesCopiedCargoCredentialsWhenTheStepCannotStart(t *testing.T) {
	src := t.TempDir()
	isolatedCaches(t)
	t.Setenv("CARGO_HOME", src)
	require.NoError(t, os.WriteFile(filepath.Join(src, "credentials.toml"), []byte("token"), 0o600))
	project := t.TempDir()
	_, _, err := Sandbox{}.Command(t.Context(), Step{Dir: project, Env: []string{}}, "jerboa-no-such-tool")
	require.Error(t, err)
	base, err := projectCacheDir(project)
	require.NoError(t, err)
	require.DirExists(t, filepath.Join(base, "cargo"), "the caches were set up before the tool was looked up")
	require.NoFileExists(t, filepath.Join(base, "cargo", "credentials.toml"))
}

// A step may remove a cache (go clean -modcache): the next step of the same
// build gets it created again instead of failing.
func TestPinnedSandboxRecreatesARemovedCache(t *testing.T) {
	isolatedCaches(t)
	project := t.TempDir()
	sb, err := Sandbox{}.PinProject(project)
	require.NoError(t, err)
	cmd, done, err := sb.Command(t.Context(), Step{Dir: project, Env: []string{}}, "true")
	require.NoError(t, err)
	done()
	var modCache string
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "GOMODCACHE="); ok {
			modCache = v
		}
	}
	require.NotEmpty(t, modCache)
	// Keep an inode alive so the new directory cannot reuse the old one's.
	require.NoError(t, os.Rename(modCache, modCache+".old"))
	_, done, err = sb.Command(t.Context(), Step{Dir: project, Env: []string{}}, "true")
	require.NoError(t, err)
	done()
	require.DirExists(t, modCache)
}
