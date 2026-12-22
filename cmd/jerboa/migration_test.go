package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRemovedPkgAndOpsMigrationErrors verifies that every removed command, flag
// and unikernel.toml key returns a clear migration error naming its replacement
// and never dials the daemon, and that none of them appear in --help output.
func TestRemovedPkgAndOpsMigrationErrors(t *testing.T) {
	e := afIsolate(t)

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"bare pkg", []string{"pkg"}, []string{"jerboa pkg was removed", "jerboa pull"}},
		{"pkg list", []string{"pkg", "list"}, []string{"jerboa pkg list was removed", "jerboa images"}},
		{"pkg search", []string{"pkg", "search", "redis"}, []string{"jerboa pkg search was removed", "jerboa pull"}},
		{"pkg get", []string{"pkg", "get", "node:20"}, []string{"jerboa pkg get was removed", "from"}},
		{"pkg remove", []string{"pkg", "remove", "node:20"}, []string{"jerboa pkg remove was removed", "jerboa rmi"}},
		{"pkg create", []string{"pkg", "create", "a:1", "./bin"}, []string{"jerboa pkg create was removed", "[[copy]]"}},
		{"pkg from-docker", []string{"pkg", "from-docker", "r:1", "redis:7"}, []string{"jerboa pkg from-docker was removed", "jerboa import"}},
		{"pkg push", []string{"pkg", "push", "a:1", "https://x"}, []string{"jerboa pkg push was removed", "jerboa push"}},
		{"pkg load", []string{"pkg", "load", "node:20"}, []string{"jerboa pkg load was removed", "jerboa pull"}},
		{"build --pkg", []string{"build", "--pkg", "node:20", t.TempDir()}, []string{"--pkg and --pkg-source were removed", "--from"}},
		{"build --pkg-source", []string{"build", "--pkg-source", "ops", t.TempDir()}, []string{"--pkg and --pkg-source were removed", "from"}},
		{"volume create --seed-pkg", []string{"volume", "create", "v1", "--seed-pkg", "postgresql:18.7"}, []string{"--seed-pkg", "--seed-image"}},
		{"volume create --pkg-source", []string{"volume", "create", "v1", "--pkg-source", "jerboa"}, []string{"--pkg-source", "--seed-image"}},
		{"volume seed --pkg", []string{"volume", "seed", "v1", "--pkg", "postgresql:18.7"}, []string{"--pkg", "--image"}},
		{"volume seed --pkg-source", []string{"volume", "seed", "v1", "--pkg-source", "ops"}, []string{"--pkg-source", "--image"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := e.run(tc.args...)
			require.Error(t, res.err)
			for _, w := range tc.want {
				require.Contains(t, res.err.Error(), w)
			}
		})
	}

	// unikernel.toml with removed keys fails with a migration hint.
	for name, content := range map[string]string{
		"build.pkgs":       "[build]\nlang = \"raw\"\npkgs = [\"postgresql:18.7\"]\n",
		"build.pkg_source": "[build]\nlang = \"raw\"\npkg_source = \"ops\"\n",
	} {
		t.Run("toml "+name, func(t *testing.T) {
			proj := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(proj, "unikernel.toml"), []byte(content), 0o644))
			res := e.run("build", proj)
			require.Error(t, res.err)
			require.Contains(t, res.err.Error(), "was removed")
			require.Contains(t, res.err.Error(), "from")
		})
	}

	require.Zero(t, e.dials.Load(), "removed commands/flags must fail locally without dialing the daemon")
}

// TestHelpHasNoPkgOrOpsReferences ensures `jerboa --help`, `jerboa build --help`,
// `jerboa volume create --help` and `jerboa volume seed --help` expose only the
// image-based interface.
func TestHelpHasNoPkgOrOpsReferences(t *testing.T) {
	helpText := func(args ...string) string {
		root := newRootCmd()
		var buf bytes.Buffer
		root.SetOut(&buf)
		root.SetErr(&buf)
		root.SetArgs(append(args, "--help"))
		require.NoError(t, root.Execute())
		return buf.String()
	}

	rootHelp := helpText()
	require.NotContains(t, rootHelp, "\n  pkg ")
	require.Contains(t, rootHelp, "import ")

	buildHelp := helpText("build")
	require.NotContains(t, buildHelp, "--pkg")
	require.NotContains(t, buildHelp, "pkg-source")
	require.NotContains(t, buildHelp, "nanovms")
	require.Contains(t, buildHelp, "--from")

	volCreateHelp := helpText("volume", "create")
	require.NotContains(t, volCreateHelp, "--seed-pkg")
	require.NotContains(t, volCreateHelp, "--pkg-source")
	require.Contains(t, volCreateHelp, "--seed-image")

	volSeedHelp := helpText("volume", "seed")
	require.NotContains(t, volSeedHelp, "--pkg")
	require.NotContains(t, volSeedHelp, "--pkg-source")
	require.Contains(t, volSeedHelp, "--image")
}
