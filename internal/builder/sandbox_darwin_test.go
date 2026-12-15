package builder

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The writable directories of a step under the real sandbox-exec: the step
// writes inside them, cannot move them or put a link in their place, and a
// directory replaced anyway fails the next step instead of making what the
// link leads to writable. The project's .git is read-only.
func TestSeatbeltKeepsWritableDirsInPlace(t *testing.T) {
	if _, err := os.Stat(sandboxExec); err != nil || !seatbeltAvailable() {
		t.Skip("sandbox-exec is not available")
	}
	isolatedCaches(t)
	root := t.TempDir()
	project := filepath.Join(root, "app")
	fakeHome := filepath.Join(root, "fakehome")
	for _, d := range []string{filepath.Join(project, ".git", "hooks"), fakeHome} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	gitConfig := filepath.Join(project, ".git", "config")
	require.NoError(t, os.WriteFile(gitConfig, []byte("[core]\n"), 0o600))

	sb, err := Sandbox{}.PinProject(project)
	require.NoError(t, err)
	// sh runs script confined in the project; it reports whether it succeeded.
	sh := func(script string) (bool, string) {
		t.Helper()
		cmd, done, err := sb.Command(t.Context(), Step{Dir: project, Env: append(os.Environ(), "FAKEHOME="+fakeHome)}, "/bin/sh", "-c", script)
		require.NoError(t, err)
		defer done()
		out, err := cmd.CombinedOutput()
		return err == nil, string(out)
	}

	ok, out := sh(`set -e; echo x > "$GOCACHE/f"; echo x > "$CARGO_HOME/f"; echo x > out.txt; echo x > "$TMPDIR/f"; mkdir -p "$CLANG_MODULE_CACHE_PATH/m"; touch .`)
	require.True(t, ok, "writing inside the caches, the project and the temporary directory: %s", out)

	for name, script := range map[string]string{
		"move the cargo cache away":        `mv "$CARGO_HOME" "$TMPDIR/moved"`,
		"remove the go cache":              `rm -rf "$GOCACHE"`,
		"move the project away":            `mv "$PWD" "$TMPDIR/moved"`,
		"move the temporary dir away":      `mv "$TMPDIR" "$PWD/moved"`,
		"rename an empty dir onto a cache": `mkdir "$TMPDIR/e" && rm -rf "$CLANG_MODULE_CACHE_PATH"/* && /usr/bin/perl -e 'rename($ARGV[0], $ARGV[1]) or die "$!\n"' "$TMPDIR/e" "$CLANG_MODULE_CACHE_PATH"`,
		"write .git/config":                `echo '[core] fsmonitor = x' >> .git/config`,
		"add a git hook":                   `echo x > .git/hooks/x`,
		"replace .git":                     `mv .git "$TMPDIR/git"`,
		"write outside":                    `echo x > "$FAKEHOME/f"`,
	} {
		ok, out := sh(script)
		require.False(t, ok, "%s: %s", name, out)
	}
	require.NoFileExists(t, filepath.Join(project, ".git", "hooks", "x"))
	data, err := os.ReadFile(gitConfig)
	require.NoError(t, err)
	require.Equal(t, "[core]\n", string(data))
	entries, err := os.ReadDir(fakeHome)
	require.NoError(t, err)
	require.Empty(t, entries)

	// A cache replaced from outside the sandbox (as a process from before
	// this confinement could): the next step fails, nothing is written
	// through the link.
	base, err := projectCacheDir(project)
	require.NoError(t, err)
	cargo := filepath.Join(base, "cargo")
	require.NoError(t, os.Rename(cargo, cargo+".old"))
	require.NoError(t, os.Symlink(fakeHome, cargo))
	_, _, err = sb.Command(t.Context(), Step{Dir: project, Env: []string{}}, "/bin/sh", "-c", "true")
	require.ErrorContains(t, err, "is not a directory")
	require.NoError(t, os.Remove(cargo))
	require.NoError(t, os.Rename(cargo+".old", cargo))

	// The same for the project.
	require.NoError(t, os.Rename(project, project+".old"))
	require.NoError(t, os.Symlink(fakeHome, project))
	_, _, err = sb.Command(t.Context(), Step{Dir: project, Env: []string{}}, "/bin/sh", "-c", "true")
	require.ErrorContains(t, err, "did a build step replace it?")
	entries, err = os.ReadDir(fakeHome)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.NoError(t, os.Remove(project))
	require.NoError(t, os.Rename(project+".old", project))

	// The per-user cache Apple tools use is not writable.
	if out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_CACHE_DIR").Output(); err == nil { //nolint:noctx // a fixed query
		if d := strings.TrimSpace(string(out)); d != "" {
			probe := filepath.Join(d, "jerboa-sandbox-probe-"+filepath.Base(root))
			ok, _ := sh(`echo x > "` + probe + `"`)
			_ = os.Remove(probe)
			require.False(t, ok, "writing to DARWIN_USER_CACHE_DIR")
		}
	}
}
