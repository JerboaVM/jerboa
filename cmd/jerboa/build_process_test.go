package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/builder"
	"github.com/AitorConS/jerboa/internal/imageconfig"
)

// A daemon from before [program] user, cwd and fork drops them: a build that
// sets them is refused there, instead of making a postgres image that builds
// and then fails at its first fork. A build that sets none of them does not
// even ask.
func TestRequireBuildProcess(t *testing.T) {
	fdIsolate(t)
	ctx := context.Background()
	dial := func(d *fdDaemon) *api.Client {
		c, err := api.Dial(d.endpoint)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	fork := builder.ProgramConfig{Fork: 128}

	old := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.1.0"}))
	err := requireBuildProcess(ctx, dial(old), fork)
	require.ErrorContains(t, err, "does not apply [program] user, cwd and fork")
	require.ErrorContains(t, err, "v0.1.0")
	require.ErrorContains(t, requireBuildProcess(ctx, dial(old), builder.ProgramConfig{User: "999:999"}), "does not apply")
	require.ErrorContains(t, requireBuildProcess(ctx, dial(old), builder.ProgramConfig{Cwd: "/srv"}), "does not apply")

	current := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "dev", "build_process": "1"}))
	require.NoError(t, requireBuildProcess(ctx, dial(current), fork))

	plain := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.1.0"}))
	require.NoError(t, requireBuildProcess(ctx, dial(plain), builder.ProgramConfig{}))
	assert.Zero(t, plain.count("Daemon.Version"))
}

// A daemon from before [templates] would build the template files as they
// are: a build that has them is refused there.
func TestRequireTemplates(t *testing.T) {
	fdIsolate(t)
	ctx := context.Background()
	dial := func(d *fdDaemon) *api.Client {
		c, err := api.Dial(d.endpoint)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	spec := &imageconfig.Spec{Version: imageconfig.SpecVersion, Files: []string{"/etc/app.conf"}}

	old := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.1.1", "build_process": "1"}))
	err := requireTemplates(ctx, dial(old), spec)
	require.ErrorContains(t, err, "does not apply [templates]")
	require.ErrorContains(t, err, "v0.1.1")

	current := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "dev", "build_process": "1", "templates": "1"}))
	require.NoError(t, requireTemplates(ctx, dial(current), spec))

	plain := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.1.1"}))
	require.NoError(t, requireTemplates(ctx, dial(plain), nil))
	assert.Zero(t, plain.count("Daemon.Version"))
}
