package apiserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/imageconfig"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

// configVolumesDir is where the daemon keeps the configuration volume of
// each VM whose image has templates, one directory per volume, under its
// data directory.
const configVolumesDir = "vm-config"

// configVolumePrefix starts the name of each of them, and its label.
const configVolumePrefix = "jcfg-"

// configVolumeSlack is the room a configuration volume has beyond the files
// it holds: Burrow's own structures.
const configVolumeSlack = 4 << 20

func (s *Server) configVolumesRoot() string {
	if s.paths.DataDir == "" {
		return ""
	}
	return filepath.Join(s.paths.DataDir, configVolumesDir)
}

// imageTemplates reads the templates of the image at disk; nil when it has
// none, or when this daemon cannot read images (no burrow), in which case
// the image runs with the files its build rendered. read says whether the
// image could be read at all: only then does nil mean it has none.
func (s *Server) imageTemplates(ctx context.Context, disk string) (img *imageconfig.Image, read bool, err error) {
	if s.burrow == nil || disk == "" {
		return nil, false, nil
	}
	// Only a Burrow file system has the files templates.json names; any
	// other disk runs as it is.
	if held, err := volume.Probe(disk); err != nil || held != volume.Burrow {
		return nil, false, nil //nolint:nilerr // a disk that cannot be probed is refused where it is opened
	}
	img, err = imageconfig.Load(ctx, imageconfig.BurrowReader(s.burrow, disk))
	if err != nil {
		return nil, true, fmt.Errorf("image %s: %w", filepath.Base(disk), err)
	}
	return img, true, nil
}

// runTemplates is what an image's templates make of a run's environment.
type runTemplates struct {
	img    *imageconfig.Image // nil when the image has no templates
	values imageconfig.Values
	// given holds the variables the run set itself, not by default.
	given map[string]bool
	// env is the environment the program gets: without the secret variables.
	env []string
	// notices name the variables of the run the image does not declare.
	notices []string
}

// resolveTemplates reads the templates of the image at disk and resolves
// them against the environment of a run. No value reaches an error.
func (s *Server) resolveTemplates(ctx context.Context, disk string, env []string) (*runTemplates, *api.RPCError) {
	img, read, err := s.imageTemplates(ctx, disk)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	// An image that declares no variables at all is configured through its
	// program's environment only: every variable of the run is meant for it,
	// and there is nothing to warn about. Only an image that does declare
	// some has a variable that may have been meant for its configuration.
	var notices []string
	if read && img != nil {
		notices = undeclaredEnvNotices(img, env)
	}
	if img == nil {
		return &runTemplates{env: env, notices: notices}, nil
	}
	values, keep, err := img.Spec.Resolve(env)
	if err != nil {
		return nil, &api.RPCError{Code: -32602, Message: err.Error()}
	}
	given := map[string]bool{}
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, declared := img.Spec.Vars[k]; declared {
				given[k] = true
			}
		}
	}
	return &runTemplates{img: img, values: values, given: given, env: keep, notices: notices}, nil
}

// undeclaredEnvNotices tells the user which variables of a run the image
// does not declare (as a template variable, a secret or one its [init]
// reads): those reach only the program's environment, and a program that
// reads its configuration from a file, or a database initialized from
// them, never sees them. Docker passes the environment as it is, so this
// is a notice, not an error. It names variables, never values.
func undeclaredEnvNotices(img *imageconfig.Image, env []string) []string {
	var names []string
	seen := map[string]bool{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		if _, declared := img.Spec.Vars[k]; declared {
			continue
		}
		names = append(names, k)
	}
	if len(names) == 0 {
		return nil
	}
	list := strings.Join(names, ", ")
	reach, they := "reach", "they"
	if len(names) == 1 {
		reach, they = "reaches", "it"
	}
	return []string{fmt.Sprintf("the image does not declare %s: %s %s only the program's environment, not the image's configuration files or database initialization", list, they, reach)}
}

// makeConfigVolume renders the templates of img with values, and initSQL
// for a MySQL image, on a read-only volume to mount at
// imageconfig.ConfigDir. The volume's disk belongs to one VM: the caller
// removes it (removeConfigVolume) if the VM is not created. No value
// reaches an error or a log.
func (s *Server) makeConfigVolume(ctx context.Context, img *imageconfig.Image, values imageconfig.Values, initSQL []byte) (*api.VolumeMountSpec, *api.RPCError) {
	root := s.configVolumesRoot()
	if root == "" {
		return nil, &api.RPCError{Code: -32000, Message: "this daemon has no data directory for the configuration of the image's templates"}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volumes: %v", err)}
	}
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume name: %v", err)}
	}
	name := configVolumePrefix + hex.EncodeToString(id[:])
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume: %v", err)}
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	// The rendered files are staged in the volume's own private directory,
	// never in a shared temporary one: they may hold secrets.
	tree := filepath.Join(dir, "tree")
	held, err := img.WriteTree(tree, values, initSQL)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	diskPath := filepath.Join(dir, "disk.img")
	size := (held + configVolumeSlack + 1<<20 - 1) &^ (1<<20 - 1)
	mkfsErr := s.runBurrowMkfs(ctx, diskPath, size, name, "--from", tree)
	// What is left of the tree is the volume's disk.
	if err := os.RemoveAll(tree); err != nil && mkfsErr == nil {
		mkfsErr = fmt.Errorf("remove the rendered files: %w", err)
	}
	if mkfsErr != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume: %v", mkfsErr)}
	}
	if err := os.Chmod(diskPath, 0o600); err != nil {
		return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume: %v", err)}
	}
	ok = true
	return &api.VolumeMountSpec{
		DiskPath:  diskPath,
		GuestPath: imageconfig.ConfigDir,
		ReadOnly:  true,
		Label:     name,
	}, nil
}

// isConfigVolume reports whether disk is a configuration volume of this
// daemon's.
func (s *Server) isConfigVolume(disk string) bool {
	root := s.configVolumesRoot()
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, filepath.Clean(disk))
	return err == nil && strings.HasPrefix(rel, configVolumePrefix) && !strings.Contains(filepath.ToSlash(rel), "../")
}

// removeConfigVolume removes the configuration volume whose disk is disk.
func (s *Server) removeConfigVolume(disk string) {
	if !s.isConfigVolume(disk) {
		return
	}
	if err := os.RemoveAll(filepath.Dir(disk)); err != nil {
		slog.Warn("configuration volume: remove", "path", filepath.Dir(disk), "err", err)
	}
}

// sweepConfigVolumes removes every configuration volume no VM mounts: those
// of removed VMs, and of runs a crash interrupted. Called with resourceMu
// held, or before the daemon serves, so no run is between rendering a
// volume and registering its VM.
func (s *Server) sweepConfigVolumes() {
	root := s.configVolumesRoot()
	if root == "" {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("configuration volumes: list", "path", root, "err", err)
		}
		return
	}
	used := map[string]bool{}
	for _, v := range s.mgr.List() {
		for _, m := range v.Cfg.Volumes {
			if s.isConfigVolume(m.DiskPath) {
				used[filepath.Base(filepath.Dir(m.DiskPath))] = true
			}
		}
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), configVolumePrefix) || used[e.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			slog.Warn("configuration volumes: remove unused", "name", e.Name(), "err", err)
		}
	}
}

// configVolumeOf returns the configuration volume a VM mounts, if any.
func (s *Server) configVolumeOf(v *vm.VM) (vm.VolumeMount, bool) {
	for _, m := range v.Cfg.Volumes {
		if s.isConfigVolume(m.DiskPath) {
			return m, true
		}
	}
	return vm.VolumeMount{}, false
}
