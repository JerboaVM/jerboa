//go:build !windows

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDockerWithoutDaemon puts on PATH a docker CLI that cannot reach its
// daemon, as with an isolated HOME that hides ~/.docker.
func fakeDockerWithoutDaemon(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// Every path of pkg from-docker that pulls says how to point the docker CLI
// at its daemon when it cannot reach it (F-m17).
func TestDockerPullFailureCarriesTheDaemonHint(t *testing.T) {
	fakeDockerWithoutDaemon(t)
	checks := map[string]func() error{
		"PinDocker": func() error {
			_, err := PinDocker(context.Background(), "alpine:latest", "linux/arm64")
			return err
		},
		"ensureDockerImage": func() error { return ensureDockerImage("alpine:latest") },
		"InspectDockerImage": func() error {
			_, err := InspectDockerImage("alpine:latest")
			return err
		},
	}
	for name, run := range checks {
		err := run()
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		for _, want := range []string{"failed to connect to the docker API", "DOCKER_HOST", "DOCKER_CONFIG"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q lacks %q", name, err, want)
			}
		}
	}
}
