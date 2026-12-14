package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	pkg "github.com/AitorConS/jerboa/internal/package"
)

// copyVolumePrefix starts the name of each volume a run copies a host
// folder into (-v DIR:/path:copy).
const copyVolumePrefix = "copy-"

// copyCleanupTimeout bounds the removal of a failed run's copied volumes.
const copyCleanupTimeout = 30 * time.Second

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
// as they are; host folders shared live are made absolute and checked to be
// directories; host folders with :copy are listed here, before anything is
// created, so a folder that cannot be copied changes nothing.
func resolveRunVolumes(specs []string) ([]api.VolumeMountSpec, []copyMount, []api.SharedFolderSpec, error) {
	var named []api.VolumeMountSpec
	var copies []copyMount
	var shares []api.SharedFolderSpec
	for _, spec := range specs {
		v, err := api.ParseRunVolume(spec)
		if err != nil {
			return nil, nil, nil, err
		}
		switch {
		case !v.Host:
			named = append(named, api.VolumeMountSpec{Name: v.Source, GuestPath: v.Guest, ReadOnly: v.ReadOnly})
		case v.Copy:
			files, err := dirSeedFiles(v.Source+":"+v.Guest+":copy", v.Source)
			if err != nil {
				return nil, nil, nil, err
			}
			copies = append(copies, copyMount{dir: v.Source, guest: v.Guest, readOnly: v.ReadOnly, files: files})
		default:
			share, err := sharedFolder(spec, v)
			if err != nil {
				return nil, nil, nil, err
			}
			shares = append(shares, share)
		}
	}
	return named, copies, shares, nil
}

// sharedFolder makes a live host folder's path absolute, as the daemon,
// which does not share the CLI's working directory, needs it.
func sharedFolder(spec string, v api.RunVolume) (api.SharedFolderSpec, error) {
	dir, err := filepath.Abs(v.Source)
	if err != nil {
		return api.SharedFolderSpec{}, fmt.Errorf("volume %q: %w", spec, err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return api.SharedFolderSpec{}, fmt.Errorf("volume %q: %w", spec, err)
	}
	if !info.IsDir() {
		return api.SharedFolderSpec{}, fmt.Errorf("volume %q: %s is not a directory", spec, v.Source)
	}
	return api.SharedFolderSpec{HostPath: dir, GuestPath: v.Guest, ReadOnly: v.ReadOnly}, nil
}

// requireSharedFolders refuses a run with live host folders before
// anything is created when the daemon's VMM cannot share them: an older
// daemon would otherwise run the VM without them.
func requireSharedFolders(cmd *cobra.Command, client *api.Client, shares []api.SharedFolderSpec) error {
	if len(shares) == 0 {
		return nil
	}
	info, err := client.DaemonInfo(cmd.Context())
	if err != nil {
		return fmt.Errorf("daemon version: %w", err)
	}
	if !info.SharedFolders {
		s := shares[0]
		return fmt.Errorf("the daemon (%s) or its Spark does not share host folders live: update Jerboa, or copy the folder into the VM instead with -v %s:%s:copy (later changes on either side are not seen by the other)", info.Version, s.HostPath, s.GuestPath)
	}
	return nil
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
		if len(created) == 0 {
			return
		}
		// An interrupt ends the run's context and closes its connection:
		// removal gets its own of both.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(cmd.Context()), copyCleanupTimeout)
		defer cancel()
		rm, err := api.Dial(*socketPath)
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: remove volumes %v: %v\n", created, err)
			return
		}
		defer func() { _ = rm.Close() }()
		for _, m := range created {
			// A VM that was registered after all mounts it: the daemon
			// refuses, and removes the volume with that VM.
			if err := rm.VolumeRemove(ctx, m.name, m.disk); err != nil {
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

// copyInterruptible makes an interrupt (Ctrl-C) or SIGTERM end cmd's context
// instead of the process while a run copies host folders and asks for its
// VM, so the run removes what it made. The returned function restores the
// process's handling and cmd's own context: attaching to the VM afterwards
// treats Ctrl-C as it always has.
func copyInterruptible(cmd *cobra.Command, on bool) (context.Context, func()) {
	orig := cmd.Context()
	if !on {
		return orig, func() {}
	}
	ctx, stop := signal.NotifyContext(orig, os.Interrupt, syscall.SIGTERM)
	cmd.SetContext(ctx)
	return ctx, func() {
		stop()
		cmd.SetContext(orig)
	}
}
