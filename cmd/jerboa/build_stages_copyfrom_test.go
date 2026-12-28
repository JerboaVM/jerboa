//go:build !windows

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/builder"
	pkg "github.com/AitorConS/jerboa/internal/package"
)

// stagesProject returns a project with go.mod and Cargo.toml and puts fake
// go and cargo tools first on PATH: go writes "elf-<n>" where -o says, n
// counting the Go stages run; cargo runs cargoScript after building.
func stagesProject(t *testing.T, cargoScript string) string {
	t.Helper()
	tools := t.TempDir()
	lfWrite(t, filepath.Join(tools, "go"), "#!/bin/sh\nn=$(cat .go-runs 2>/dev/null || echo 0); n=$((n+1)); echo $n > .go-runs\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -o ]; then printf elf-$n > \"$2\"; fi; shift; done\n")
	lfWrite(t, filepath.Join(tools, "cargo"), "#!/bin/sh\nset -e\nmkdir -p target/$CARGO_BUILD_TARGET/release\nprintf rust > target/$CARGO_BUILD_TARGET/release/app\n"+cargoScript)
	for _, name := range []string{"go", "cargo"} {
		require.NoError(t, os.Chmod(filepath.Join(tools, name), 0o700)) //nolint:gosec // the test's own scripts must be executable
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+"/bin"+string(os.PathListSeparator)+"/usr/bin")
	project := t.TempDir()
	lfWrite(t, filepath.Join(project, "go.mod"), "module app\n")
	lfWrite(t, filepath.Join(project, "Cargo.toml"), "[package]\nname = \"app\"\n")
	return project
}

// runStages runs buildStages for cfg and returns the build context's
// entries, cleaning up what the build leaves.
func runStages(t *testing.T, cfg *builder.Config, project string) (map[string]string, []pkg.File, func()) {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	binary, _, _, _, files, cleanup, cleanupKept, err := buildStages(cmd, cfg, builder.Sandbox{Off: true}, project, nil, "", "", "", io.Discard, io.Discard)
	require.NoError(t, err)
	if cleanup {
		t.Cleanup(func() { _ = os.Remove(binary) })
	}
	r := buildContextReader(pkg.File{HostPath: binary}, "", files)
	defer func() { _ = r.Close() }()
	entries, err := lfTarEntries(r)
	require.NoError(t, err)
	return entries, files, cleanupKept
}

// A copy_from artifact is the file its stage produced, whatever a later
// stage does to that path in the project afterwards.
func TestBuildStagesCopyFromStreamsOnlyTheStageOutput(t *testing.T) {
	secret := lfWrite(t, filepath.Join(t.TempDir(), "credentials.json"), "secret")
	// The Rust stage swaps the Go stage's output for a link.
	project := stagesProject(t, "rm -f .jerboa-build-binary\nln -s \""+secret+"\" .jerboa-build-binary\n")
	cfg := &builder.Config{Stages: []builder.StageConfig{
		{Name: "helper", Lang: "go"},
		{Name: "app", Lang: "rust", CopyFrom: []builder.CopyFromConfig{{Stage: "helper", Src: "helper", Dst: "/bin/helper"}}},
	}}
	entries, files, cleanupKept := runStages(t, cfg, project)
	require.Equal(t, "elf-1", entries["bin/helper"])
	for name, content := range entries {
		require.NotContains(t, content, "secret", name)
	}

	// The copy is private to the build and removed with it, and carries
	// explicit 0755 permissions so Windows NTFS (which lacks an execute bit)
	// cannot downgrade a compiled stage binary to 0666.
	var kept string
	var keptMode os.FileMode
	for _, f := range files {
		if f.GuestPath == "bin/helper" {
			kept = f.HostPath
			keptMode = f.Mode
		}
	}
	require.Equal(t, os.FileMode(0o755), keptMode)
	require.False(t, within(kept, project), "the copy is outside the project: %s", kept)
	info, err := os.Stat(filepath.Dir(kept))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	cleanupKept()
	require.NoFileExists(t, kept)
}

// Every Go stage writes the same output path: a copy_from of an earlier Go
// stage still gets that stage's binary, not the one a later stage built.
func TestBuildStagesCopyFromAnEarlierGoStage(t *testing.T) {
	project := stagesProject(t, "")
	cfg := &builder.Config{Stages: []builder.StageConfig{
		{Name: "a", Lang: "go"},
		{Name: "b", Lang: "go", CopyFrom: []builder.CopyFromConfig{{Stage: "a", Src: "a", Dst: "/bin/a"}}},
	}}
	entries, _, cleanupKept := runStages(t, cfg, project)
	defer cleanupKept()
	require.Equal(t, "elf-1", entries["bin/a"], "stage a's binary")
	require.Equal(t, "elf-2", entries[buildProgramPath], "stage b's binary is the program")
}

// within reports whether path lies under dir.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// A stage whose output is a link when it ends fails the build instead of
// packaging the link's target.
func TestBuildStagesRejectAStageOutputThatIsNotARegularFile(t *testing.T) {
	secret := lfWrite(t, filepath.Join(t.TempDir(), "credentials.json"), "secret")
	project := stagesProject(t, "")
	tools := filepath.SplitList(os.Getenv("PATH"))[0]
	lfWrite(t, filepath.Join(tools, "go"), "#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -o ]; then ln -s \""+secret+"\" \"$2\"; fi; shift; done\n")
	require.NoError(t, os.Chmod(filepath.Join(tools, "go"), 0o700)) //nolint:gosec // the test's own script must be executable
	// No stage copies from it, so only the check at the end of the stage
	// sees the link.
	cfg := &builder.Config{Stages: []builder.StageConfig{
		{Name: "helper", Lang: "rust"},
		{Name: "app", Lang: "go"},
	}}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	_, _, _, _, _, _, _, err := buildStages(cmd, cfg, builder.Sandbox{Off: true}, project, nil, "", "", "", io.Discard, io.Discard)
	require.ErrorContains(t, err, "is not a regular file")
}

// keepStageOutput copies only the regular file the stage ended with.
func TestKeepStageOutputRefusesAChangedOutput(t *testing.T) {
	dir := t.TempDir()
	out := lfWrite(t, filepath.Join(dir, "out"), "elf")
	walked, err := os.Lstat(out)
	require.NoError(t, err)

	t.Run("replaced by another file", func(t *testing.T) {
		other := lfWrite(t, filepath.Join(dir, "other"), "other")
		swapped := filepath.Join(dir, "swapped")
		require.NoError(t, os.Rename(other, swapped))
		_, err := keepStageOutput(swapped, walked, filepath.Join(t.TempDir(), "kept"))
		require.ErrorContains(t, err, "changed after the stage ended")
	})
	t.Run("replaced by a link", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		require.NoError(t, os.Symlink(out, link))
		dst := filepath.Join(t.TempDir(), "kept")
		_, err := keepStageOutput(link, walked, dst)
		require.Error(t, err)
		require.NoFileExists(t, dst)
	})
	t.Run("replaced by a directory", func(t *testing.T) {
		sub := filepath.Join(dir, "sub")
		require.NoError(t, os.Mkdir(sub, 0o700))
		_, err := keepStageOutput(sub, walked, filepath.Join(t.TempDir(), "kept"))
		require.Error(t, err)
	})
	t.Run("unchanged", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "kept")
		kept, err := keepStageOutput(out, walked, dst)
		require.NoError(t, err)
		require.True(t, kept.Mode().IsRegular())
		data, err := os.ReadFile(dst) //nolint:gosec // the test's own file
		require.NoError(t, err)
		require.Equal(t, "elf", string(data))
	})
}
