package apiserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// maxSharedFolders is how many host folders a VM of this daemon may share
// live: 0 when its VMM shares none.
func (s *Server) maxSharedFolders() int {
	if m, ok := s.mgr.(interface{ MaxSharedFolders() int }); ok {
		return m.MaxSharedFolders()
	}
	return 0
}

// checkSharedFolders turns a run's live host folders into the VM's, each
// checked by hostSharePathCheck.
func (s *Server) checkSharedFolders(ctx context.Context, specs []api.SharedFolderSpec) ([]vm.SharedFolder, *api.RPCError) {
	if len(specs) == 0 {
		return nil, nil
	}
	maxShares := s.maxSharedFolders()
	if maxShares == 0 {
		return nil, &api.RPCError{Code: -32000, Message: "this daemon's Spark does not share host folders live: update Spark, or copy the folder into the VM with -v DIR:/path:copy"}
	}
	if len(specs) > maxShares {
		return nil, &api.RPCError{Code: -32602, Message: fmt.Sprintf("a VM shares at most %d host folders", maxShares)}
	}
	out := make([]vm.SharedFolder, 0, len(specs))
	for _, spec := range specs {
		dir, err := hostSharePathCheck(ctx, spec.HostPath)
		if err != nil {
			return nil, &api.RPCError{Code: -32602, Message: err.Error()}
		}
		out = append(out, vm.SharedFolder{HostPath: dir, GuestPath: spec.GuestPath, ReadOnly: spec.ReadOnly})
	}
	return out, nil
}

// hostSharePathCheck is checkHostSharePath; tests replace it.
var hostSharePathCheck = checkHostSharePath

// checkHostSharePath allows a client-supplied folder only from a local
// caller who owns it (or is root, or is the daemon's own user), as
// checkHostImagePath does for disks: the VMM reads and writes it with the
// daemon's privileges, so it must not reach a folder the caller could not.
// The path is resolved here, once: the VMM opens the directory it names,
// and confines every request below it.
func checkHostSharePath(ctx context.Context, p string) (string, error) {
	uid, ok := callerUID(ctx)
	if !ok {
		return "", fmt.Errorf("host folders are shared only with local clients; copy the folder into the VM with -v DIR:/path:copy instead")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("host folder %q must be absolute", p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("host folder: %w", err)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("host folder: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("host folder %q is not a directory", p)
	}
	if uid == 0 || uid == uint32(os.Getuid()) { //nolint:gosec // uids fit in 32 bits
		return real, nil
	}
	if owner, ok := fileOwner(info); !ok || owner != uid {
		return "", fmt.Errorf("host folder %q is not owned by the calling user", p)
	}
	return real, nil
}

// sharedFoldersToSpec is the wire form of a VM's shared folders.
func sharedFoldersToSpec(shares []vm.SharedFolder) []api.SharedFolderSpec {
	if len(shares) == 0 {
		return nil
	}
	out := make([]api.SharedFolderSpec, len(shares))
	for i, f := range shares {
		out[i] = api.SharedFolderSpec{HostPath: f.HostPath, GuestPath: f.GuestPath, ReadOnly: f.ReadOnly}
	}
	return out
}
