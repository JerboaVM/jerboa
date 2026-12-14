package apiserver

import (
	"log/slog"
	"path/filepath"

	"github.com/AitorConS/jerboa/internal/vm"
)

// dropEphemeralVolumes removes the ephemeral volumes (jerboa run -v
// DIR:/path:copy) among mounts that no registered VM mounts any longer:
// those of a VM just removed. A restart's replacement mounts the same
// disks, so they stay while it is registered. Called with resourceMu held.
func (s *Server) dropEphemeralVolumes(mounts []vm.VolumeMount) {
	if s.volStore == nil || len(mounts) == 0 {
		return
	}
	used := s.mountedDisks()
	for _, m := range mounts {
		if used[filepath.Clean(m.DiskPath)] {
			continue
		}
		s.dropEphemeral(m.Name(), m.DiskPath)
	}
}

// sweepEphemeralVolumes removes the ephemeral volumes no VM mounts: those
// a client made for a run that never registered its VM (the client was
// interrupted between seeding the volume and the run). Called before the
// daemon serves, so no client is between those two steps.
func (s *Server) sweepEphemeralVolumes() {
	if s.volStore == nil {
		return
	}
	vols, err := s.volStore.List()
	if err != nil {
		slog.Warn("ephemeral volumes: list", "err", err)
		return
	}
	used := s.mountedDisks()
	for _, v := range vols {
		if v.Ephemeral && !used[filepath.Clean(v.DiskPath)] {
			s.dropEphemeral(v.ID, v.DiskPath)
		}
	}
}

func (s *Server) mountedDisks() map[string]bool {
	used := map[string]bool{}
	for _, v := range s.mgr.List() {
		for _, m := range v.Cfg.Volumes {
			used[filepath.Clean(m.DiskPath)] = true
		}
	}
	return used
}

// dropEphemeral removes the volume name when it is ephemeral and its disk
// is disk: a mount's path names the volume to check, never another one.
func (s *Server) dropEphemeral(name, disk string) {
	v, err := s.volStore.Get(name)
	if err != nil || !v.Ephemeral || filepath.Clean(v.DiskPath) != filepath.Clean(disk) {
		return
	}
	if err := s.volStore.Remove(name); err != nil {
		slog.Warn("ephemeral volume: remove", "volume", name, "err", err)
		return
	}
	slog.Info("ephemeral volume removed with its VM", "volume", name)
}
