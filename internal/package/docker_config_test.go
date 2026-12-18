package pkg

import (
	"strings"
	"testing"
)

func TestParseDockerConfig(t *testing.T) {
	data := []byte(`{"Entrypoint":["/usr/local/bin/redis-server"],"Cmd":["--appendonly","yes"],"Env":["PATH=/usr/local/bin","REDIS_VERSION=7.2"]}`)
	cfg, err := ParseDockerConfig(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := cfg.ProgramCandidate(); got != "/usr/local/bin/redis-server" {
		t.Fatalf("program candidate = %q", got)
	}
	args := cfg.ProgramArgs()
	if len(args) != 2 || args[0] != "--appendonly" || args[1] != "yes" {
		t.Fatalf("program args = %v", args)
	}
	if len(cfg.Env) != 2 {
		t.Fatalf("env = %v", cfg.Env)
	}
}

func TestParseDockerConfigCmdOnly(t *testing.T) {
	cfg, err := ParseDockerConfig([]byte(`{"Cmd":["node","server.js"]}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := cfg.ProgramCandidate(); got != "node" {
		t.Fatalf("program candidate = %q", got)
	}
	args := cfg.ProgramArgs()
	if len(args) != 1 || args[0] != "server.js" {
		t.Fatalf("program args = %v", args)
	}
}

func TestParseDockerConfigEmpty(t *testing.T) {
	cfg, err := ParseDockerConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := cfg.ProgramCandidate(); got != "" {
		t.Fatalf("expected empty candidate, got %q", got)
	}
	if args := cfg.ProgramArgs(); args != nil {
		t.Fatalf("expected nil args, got %v", args)
	}
}

func TestParseDockerConfigInvalid(t *testing.T) {
	if _, err := ParseDockerConfig([]byte(`not json`)); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestResolveDockerProgramPathAbsolute(t *testing.T) {
	// Absolute paths are returned as-is without touching docker.
	got, err := ResolveDockerProgramPath("ignored:latest", "/usr/local/bin/redis-server")
	if err != nil {
		t.Fatalf("resolve absolute: %v", err)
	}
	if got != "/usr/local/bin/redis-server" {
		t.Fatalf("resolved = %q", got)
	}
}

func TestIsShellLauncher(t *testing.T) {
	shell := []string{
		"/usr/local/bin/docker-entrypoint.sh",
		"docker-entrypoint.sh",
		"sh", "/bin/sh", "bash", "/usr/bin/tini", "dumb-init",
	}
	for _, s := range shell {
		if !IsShellLauncher(s) {
			t.Errorf("IsShellLauncher(%q) = false, want true", s)
		}
	}
	notShell := []string{
		"/usr/local/bin/redis-server",
		"node",
		"/usr/local/pgsql/bin/postgres",
		"java",
	}
	for _, s := range notShell {
		if IsShellLauncher(s) {
			t.Errorf("IsShellLauncher(%q) = true, want false", s)
		}
	}
}

// A docker CLI that cannot reach its daemon is explained: the CLI reads its
// context from $HOME/.docker, which a changed HOME hides.
func TestDockerDaemonHint(t *testing.T) {
	hint := dockerDaemonHint("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?")
	if !strings.Contains(hint, "DOCKER_CONFIG") || !strings.Contains(hint, "DOCKER_HOST") {
		t.Fatalf("hint = %q", hint)
	}
	// Docker 28 and later word it differently (F-m17: the hint was missing).
	hint = dockerDaemonHint("failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory")
	if !strings.Contains(hint, "DOCKER_CONFIG") || !strings.Contains(hint, "DOCKER_HOST") {
		t.Fatalf("hint for the newer wording = %q", hint)
	}
	if got := dockerDaemonHint("manifest unknown"); got != "" {
		t.Fatalf("a hint for another failure: %q", got)
	}
}
