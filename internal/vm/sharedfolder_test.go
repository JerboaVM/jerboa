//go:build linux || (darwin && arm64)

package vm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Live folders go to Spark as shared-folders, tagged virtfs<N>, and to the
// guest as virtfs<N>:/path lines of its mounts file, beside the volumes'.
func TestNativeFCConfigSharedFolders(t *testing.T) {
	site, data := t.TempDir(), t.TempDir()
	c := Config{
		Volumes: []VolumeMount{{DiskPath: "/v/db/disk.img", GuestPath: "/db", Label: "db"}},
		SharedFolders: []SharedFolder{
			{HostPath: site, GuestPath: "/usr/share/nginx/html", ReadOnly: true},
			{HostPath: data, GuestPath: "/data"},
		},
	}
	m := newFakeSparkManager(t, fakeVMM("block"))
	path, err := m.writeNativeFCConfig("0123456789ab", c, "/root.img")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(path)) })
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg struct {
		SharedFolders []map[string]any  `json:"shared-folders"`
		Firmware      map[string]string `json:"firmware"`
	}
	require.NoError(t, json.Unmarshal(raw, &cfg))
	require.Equal(t, []map[string]any{
		{"tag": "virtfs0", "path_on_host": site, "is_read_only": true},
		{"tag": "virtfs1", "path_on_host": data},
	}, cfg.SharedFolders)
	mounts, err := os.ReadFile(cfg.Firmware["opt/uni/mounts"])
	require.NoError(t, err)
	require.Equal(t, "db:/db\nvirtfs0:/usr/share/nginx/html\nvirtfs1:/data", string(mounts))

	// Without folders the key is absent: a Spark that does not know it
	// refuses the whole configuration.
	path, err = m.writeNativeFCConfig("0123456789ac", Config{}, "/root.img")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(path)) })
	raw, err = os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "shared-folders")
}

func TestValidateSharedFolders(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	one := []SharedFolder{{HostPath: dir, GuestPath: "/srv"}}
	require.NoError(t, validateSharedFolders(nil, 0))
	require.NoError(t, validateSharedFolders(one, 8))
	require.ErrorContains(t, validateSharedFolders(one, 0), "-v DIR:/path:copy")
	require.ErrorContains(t, validateSharedFolders(append(one, one...), 1), "at most 1")
	require.ErrorContains(t, validateSharedFolders([]SharedFolder{{HostPath: file, GuestPath: "/srv"}}, 8), "not a directory")
	require.Error(t, validateSharedFolders([]SharedFolder{{HostPath: filepath.Join(dir, "gone"), GuestPath: "/srv"}}, 8))
}

// A Spark that does not announce shared folders has none to offer; one
// that does gives its bound.
func TestMaxSharedFolders(t *testing.T) {
	m := newFakeSparkManager(t, fakeVMM("block"))
	m.fcCapsOnce.Do(func() { m.fcCaps = fcCapabilities{declared: true} })
	require.Zero(t, m.MaxSharedFolders())
	m = newFakeSparkManager(t, fakeVMM("block"))
	m.fcCapsOnce.Do(func() { m.fcCaps = fcCapabilities{declared: true, SharedFolders: true, MaxSharedFolders: 8} })
	require.Equal(t, 8, m.MaxSharedFolders())
}

// The guest path reaches the guest as a line of its mounts file.
func TestValidateConfigSharedFolders(t *testing.T) {
	base := Config{ImagePath: "/img", Memory: "256M", CPUs: 1}
	for _, bad := range []SharedFolder{
		{HostPath: "rel/dir", GuestPath: "/srv"},
		{HostPath: "/h", GuestPath: "srv"},
		{HostPath: "/h", GuestPath: "/srv\nvirtfs1:/etc"},
		{HostPath: "/h", GuestPath: "/a b"},
	} {
		c := base
		c.SharedFolders = []SharedFolder{bad}
		err := validateVMConfig(c)
		require.Error(t, err, "%+v", bad)
		require.True(t, strings.Contains(err.Error(), "SharedFolders[0]"), err.Error())
	}
}

// A VM that shares folders live is refused before it is paused.
func TestSnapshotEligibleSharedFolders(t *testing.T) {
	c := Config{NetworkName: "n", ImageKernel: imageKernelJerboa, SharedFolders: []SharedFolder{{HostPath: "/h", GuestPath: "/srv"}}}
	err := snapshotEligible(c, fcCapabilities{GIC: "v3"})
	require.ErrorIs(t, err, ErrSnapshotUnsupported)
	require.ErrorContains(t, err, "shares host folders live")
}
