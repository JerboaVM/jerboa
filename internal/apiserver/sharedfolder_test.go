//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// sharingMgr is a manager whose VMM shares up to max folders.
type sharingMgr struct {
	vm.Manager
	max int
}

func (m sharingMgr) MaxSharedFolders() int { return m.max }

func TestCheckHostSharePath(t *testing.T) {
	ctx := localCaller(t)
	dir := t.TempDir()
	want, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	got, err := checkHostSharePath(ctx, dir)
	require.NoError(t, err)
	require.Equal(t, want, got)

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err == nil {
		got, err = checkHostSharePath(ctx, link)
		require.NoError(t, err)
		require.Equal(t, want, got, "the folder is resolved once, by the daemon")
	}

	_, err = checkHostSharePath(ctx, "site")
	require.ErrorContains(t, err, "absolute")
	file := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = checkHostSharePath(ctx, file)
	require.ErrorContains(t, err, "not a directory")
	_, err = checkHostSharePath(ctx, filepath.Join(dir, "missing"))
	require.Error(t, err)
	_, err = checkHostSharePath(context.Background(), dir)
	require.ErrorContains(t, err, "local clients")
}

func TestCheckSharedFolders(t *testing.T) {
	ctx := localCaller(t)
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	specs := []api.SharedFolderSpec{{HostPath: dir, GuestPath: "/srv", ReadOnly: true}}

	// A VMM that cannot share them: refused, pointing at :copy, and not
	// announced to clients.
	s := &Server{mgr: sharingMgr{Manager: vm.NewMockManager()}}
	_, rerr := s.checkSharedFolders(ctx, specs)
	require.NotNil(t, rerr)
	require.Contains(t, rerr.Message, "-v DIR:/path:copy")
	info, rerr := s.handleDaemonVersion()
	require.Nil(t, rerr)
	require.NotContains(t, info, "shared_folders")

	s = &Server{mgr: sharingMgr{Manager: vm.NewMockManager(), max: 1}}
	got, rerr := s.checkSharedFolders(ctx, specs)
	require.Nil(t, rerr)
	require.Equal(t, []vm.SharedFolder{{HostPath: real, GuestPath: "/srv", ReadOnly: true}}, got)
	require.Equal(t, []api.SharedFolderSpec{{HostPath: real, GuestPath: "/srv", ReadOnly: true}}, sharedFoldersToSpec(got), "inspect shows the folder as the VM got it")
	_, rerr = s.checkSharedFolders(ctx, append(specs, specs...))
	require.NotNil(t, rerr)
	require.Contains(t, rerr.Message, "at most 1")
	info, rerr = s.handleDaemonVersion()
	require.Nil(t, rerr)
	require.Equal(t, "1", info.(map[string]string)["shared_folders"])

	got, rerr = s.checkSharedFolders(ctx, nil)
	require.Nil(t, rerr)
	require.Nil(t, got)
}
