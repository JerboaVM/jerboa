// Package pkg provides ELF binary validation, guest file metadata, content
// digesting, and Docker image inspection/extraction for `jerboa import` and
// image builds.
package pkg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/AitorConS/jerboa/internal/childproc"
	"github.com/AitorConS/jerboa/internal/naming"
)

// ArchSlug returns the target Linux guest architecture slug ("amd64" or
// "arm64") matching the current host unless overridden by JERBOA_PACKAGE_ARCH.
func ArchSlug() string {
	if arch := os.Getenv("JERBOA_PACKAGE_ARCH"); arch == "arm64" || arch == "amd64" {
		return arch
	}
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "amd64"
}

// maxExtractedBytes caps the total uncompressed size read from an imported
// container filesystem archive.
var maxExtractedBytes int64 = 4 << 30 // 4 GiB

// File represents a file to be included in a unikernel image, with both
// its host path (on the build machine) and its guest path (inside the image).
type File struct {
	Reference *Reference `json:"-"`
	HostPath  string
	GuestPath string
	// IsDir marks an empty directory to create inside the image (no host file).
	IsDir bool
	// Mode, when non-zero, overrides the host file's POSIX permission bits in
	// the image (needed on Windows, where NTFS has no execute bit, and when
	// streaming tar build contexts through a Windows daemon).
	Mode os.FileMode `json:"-"`
	// FromContext marks a file taken from the build context — the project's own
	// sources — rather than from a lower layer. Context files sit on top: they
	// shadow lower files at the same guest path (see ApplyContextPrecedence).
	FromContext bool
	// Walked is, for a file the build may stream from a directory its build
	// steps could write to, the file that was checked when it was listed
	// (for a symlink, the file it led to). The file is streamed only if it is
	// still that one, so a file swapped for a link after the check is
	// refused.
	Walked os.FileInfo `json:"-"`
	// LinkRoot is set when HostPath was a symlink when it was listed: the
	// directory the link must still resolve within when it is streamed.
	LinkRoot string `json:"-"`
}

// validatePackageRef validates a package name/version pair recorded in legacy
// image manifests or SBOM provenance entries.
func validatePackageRef(name, version string) error {
	if err := naming.ValidateResourceName("package", name); err != nil {
		return err
	}
	if err := naming.ValidateResourceName("package version", version); err != nil {
		return err
	}
	return nil
}

// tarEntryName normalizes a guest path to a clean relative tar entry path.
func tarEntryName(guest string) string {
	clean := path.Clean("/" + filepath.ToSlash(guest))
	return strings.TrimPrefix(clean, "/")
}

// DockerImageConfig is the subset of an OCI image config used by `jerboa import`
// to derive a program's entrypoint, arguments, working directory, and environment.
type DockerImageConfig struct {
	WorkingDir string   `json:"WorkingDir"`
	Entrypoint []string `json:"Entrypoint"`
	Cmd        []string `json:"Cmd"`
	Env        []string `json:"Env"`
}

// InspectDockerImage reads an image's OCI config via `docker image inspect`,
// pulling the image first when it is not available locally.
func InspectDockerImage(image string) (*DockerImageConfig, error) {
	out, err := dockerInspectConfig(image)
	if err != nil {
		// The image may simply not be pulled yet; docker inspect does not pull.
		if pullErr := runDocker("pull", image); pullErr != nil {
			return nil, fmt.Errorf("docker inspect %s: %w (docker pull also failed: %w)", image, err, pullErr)
		}
		out, err = dockerInspectConfig(image)
		if err != nil {
			return nil, fmt.Errorf("docker inspect %s: %w", image, err)
		}
	}
	return ParseDockerConfig(out)
}

func dockerInspectConfig(image string) ([]byte, error) {
	cmd := exec.Command("docker", "image", "inspect", "-f", "{{json .Config}}", image) //nolint:noctx // interactive CLI call
	childproc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("docker image inspect %s: %w", image, err)
	}
	return out, nil
}

// ParseDockerConfig parses the JSON printed by
// `docker image inspect -f '{{json .Config}}'`.
func ParseDockerConfig(data []byte) (*DockerImageConfig, error) {
	var cfg DockerImageConfig
	if err := json.Unmarshal(bytes.TrimSpace(data), &cfg); err != nil {
		return nil, fmt.Errorf("parse docker image config: %w", err)
	}
	return &cfg, nil
}

// ProgramCandidate returns the path of the program the image would run:
// the first Entrypoint element, or the first Cmd element when there is no
// entrypoint. Empty when the image declares neither.
func (c *DockerImageConfig) ProgramCandidate() string {
	if len(c.Entrypoint) > 0 {
		return c.Entrypoint[0]
	}
	if len(c.Cmd) > 0 {
		return c.Cmd[0]
	}
	return ""
}

// ProgramArgs returns the argv[1..] that accompany ProgramCandidate:
// the rest of Entrypoint plus all of Cmd (Docker's ENTRYPOINT+CMD semantics),
// or the rest of Cmd when there is no entrypoint.
func (c *DockerImageConfig) ProgramArgs() []string {
	if len(c.Entrypoint) > 0 {
		return append(append([]string{}, c.Entrypoint[1:]...), c.Cmd...)
	}
	if len(c.Cmd) > 0 {
		return append([]string{}, c.Cmd[1:]...)
	}
	return nil
}

// IsShellLauncher reports whether the program path looks like a shell or a
// shell script — the standard Docker entrypoint pattern that cannot work in a
// single-process unikernel (there is no shell to run it and no exec to hand
// off to the real program).
func IsShellLauncher(program string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(program)))
	if strings.HasSuffix(base, ".sh") {
		return true
	}
	switch base {
	case "sh", "bash", "dash", "ash", "tini", "dumb-init", "docker-entrypoint":
		return true
	}
	return false
}

// ResolveDockerProgramPath resolves a program name from an image's config to an
// absolute path inside the container (e.g. "node" → "/usr/local/bin/node"),
// using the exported filesystem and OCI PATH. Absolute inputs are returned
// as-is.
func ResolveDockerProgramPath(image, program string) (string, error) {
	if strings.HasPrefix(program, "/") {
		return program, nil
	}
	cfg, err := InspectDockerImage(image)
	if err != nil {
		return "", err
	}
	fs, cleanup, err := exportContainerFS(image)
	if err != nil {
		return "", err
	}
	defer cleanup()
	return resolveDockerProgram(fs, cfg, program)
}

func resolveDockerProgram(fs *containerFS, cfg *DockerImageConfig, program string) (string, error) {
	searchPath := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, env := range cfg.Env {
		if strings.HasPrefix(env, "PATH=") {
			searchPath = strings.TrimPrefix(env, "PATH=")
		}
	}
	for _, dir := range strings.Split(searchPath, ":") {
		candidate := path.Join("/", cfg.WorkingDir, dir, program)
		if strings.HasPrefix(dir, "/") {
			candidate = path.Join(dir, program)
		}
		if strings.Contains(program, "/") {
			candidate = path.Join("/", cfg.WorkingDir, program)
		}
		if resolved, err := fs.resolve(candidate); err == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("program %q not found on container PATH", program)
}
