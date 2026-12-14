package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	pkg "github.com/AitorConS/jerboa/internal/package"
)

// copyVolumePrefix starts the name of each volume a run copies a host
// folder into (-v DIR:/path:copy).
const copyVolumePrefix = "copy-"

// copySlack is the room a copied folder's volume has beyond its files:
// Burrow's own structures, and some to write in.
const copySlack = 64 << 20

// copyMount is a host folder a run copies into a volume of the VM's own.
type copyMount struct {
	dir      string
	guest    string
	readOnly bool
	files    []pkg.File
}

// resolveRunVolumes parses run's -v values: named volumes go to the daemon
// as they are; host folders with :copy are listed here, before anything is
// created, so a folder that cannot be copied changes nothing.
func resolveRunVolumes(specs []string) ([]api.VolumeMountSpec, []copyMount, error) {
	var named []api.VolumeMountSpec
	var copies []copyMount
	for _, spec := range specs {
		v, err := api.ParseRunVolume(spec)
		if err != nil {
			return nil, nil, err
		}
		if !v.Copy {
			named = append(named, api.VolumeMountSpec{Name: v.Source, GuestPath: v.Guest, ReadOnly: v.ReadOnly})
			continue
		}
		files, err := dirSeedFiles(v.Source)
		if err != nil {
			return nil, nil, fmt.Errorf("volume %q: %w", spec, err)
		}
		copies = append(copies, copyMount{dir: v.Source, guest: v.Guest, readOnly: v.ReadOnly, files: files})
	}
	return named, copies, nil
}

// copyVolumeSize is the size of a volume that holds files: their bytes, a
// block for each, and copySlack, in whole MiB.
func copyVolumeSize(files []pkg.File) int64 {
	var n int64
	for _, f := range files {
		n += 4096
		if f.Walked != nil {
			n += f.Walked.Size()
		}
	}
	n += copySlack
	return (n + 1<<20 - 1) &^ (1<<20 - 1)
}

// makeCopyVolumes creates an ephemeral volume for each copy, seeded with
// its folder, and returns their mounts and a function that removes them,
// for a run that fails before its VM mounts them. Once the VM is
// registered, the daemon removes them with it.
func makeCopyVolumes(cmd *cobra.Command, socketPath *string, client *api.Client, copies []copyMount) ([]api.VolumeMountSpec, func(), error) {
	if len(copies) == 0 {
		return nil, func() {}, nil
	}
	info, err := client.DaemonInfo(cmd.Context())
	if err != nil {
		return nil, nil, fmt.Errorf("daemon version: %w", err)
	}
	if !info.VolumeCopy {
		return nil, nil, fmt.Errorf("the daemon (%s) does not remove copied folders with their VM: update it to use DIR:/path:copy", info.Version)
	}
	type made struct{ name, disk string }
	var created []made
	cleanup := func() {
		// The run's own context may be what ended: removal gets its own.
		ctx := context.WithoutCancel(cmd.Context())
		for _, m := range created {
			if err := client.VolumeRemove(ctx, m.name, m.disk); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: remove volume %s: %v\n", m.name, err)
			}
		}
	}
	verbose := false
	var mounts []api.VolumeMountSpec
	for _, c := range copies {
		var id [6]byte
		if _, err := rand.Read(id[:]); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("volume name: %w", err)
		}
		name := copyVolumePrefix + hex.EncodeToString(id[:])
		vol, err := client.VolumeCreateEphemeral(cmd.Context(), name, copyVolumeSize(c.files))
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("volume for %s: %w", c.dir, err)
		}
		created = append(created, made{name: name, disk: vol.DiskPath})
		if err := seedVolumeFromDir(cmd, socketPath, &verbose, name, c.dir, c.files, cmd.ErrOrStderr()); err != nil {
			cleanup()
			return nil, nil, err
		}
		mounts = append(mounts, api.VolumeMountSpec{Name: name, GuestPath: c.guest, ReadOnly: c.readOnly})
	}
	return mounts, cleanup, nil
}
