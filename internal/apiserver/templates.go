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
// the image runs with the files its build rendered.
func (s *Server) imageTemplates(ctx context.Context, disk string) (*imageconfig.Image, error) {
	if s.burrow == nil || disk == "" {
		return nil, nil
	}
	// Only a Burrow file system has the files templates.json names; any
	// other disk runs as it is.
	if held, err := volume.Probe(disk); err != nil || held != volume.Burrow {
		return nil, nil //nolint:nilerr // a disk that cannot be probed is refused where it is opened
	}
	img, err := imageconfig.Load(ctx, imageconfig.BurrowReader(s.burrow, disk))
	if err != nil {
		return nil, fmt.Errorf("image %s: %w", filepath.Base(disk), err)
	}
	return img, nil
}

// renderTemplates renders the templates of the image at disk with the
// environment of a run. It returns the environment the program is to get
// (without the secret variables) and the configuration volume to mount, or
// nil when the image has no templates. The volume's disk is the run's own:
// the caller removes it (removeConfigVolume) if the VM is not created. No
// value reaches an error or a log.
func (s *Server) renderTemplates(ctx context.Context, disk string, env []string) ([]string, *api.VolumeMountSpec, *api.RPCError) {
	img, err := s.imageTemplates(ctx, disk)
	if err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if img == nil {
		return env, nil, nil
	}
	values, keep, err := img.Spec.Resolve(env)
	if err != nil {
		return nil, nil, &api.RPCError{Code: -32602, Message: err.Error()}
	}
	root := s.configVolumesRoot()
	if root == "" {
		return nil, nil, &api.RPCError{Code: -32000, Message: "this daemon has no data directory for the configuration of the image's templates"}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volumes: %v", err)}
	}
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume name: %v", err)}
	}
	name := configVolumePrefix + hex.EncodeToString(id[:])
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume: %v", err)}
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
	held, err := img.WriteTree(tree, values)
	if err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	diskPath := filepath.Join(dir, "disk.img")
	size := (held + configVolumeSlack + 1<<20 - 1) &^ (1<<20 - 1)
	mkfsErr := s.runBurrowMkfs(ctx, diskPath, size, name, "--from", tree)
	// What is left of the tree is the volume's disk.
	if err := os.RemoveAll(tree); err != nil && mkfsErr == nil {
		mkfsErr = fmt.Errorf("remove the rendered files: %w", err)
	}
	if mkfsErr != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume: %v", mkfsErr)}
	}
	if err := os.Chmod(diskPath, 0o600); err != nil {
		return nil, nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("configuration volume: %v", err)}
	}
	ok = true
	return keep, &api.VolumeMountSpec{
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
