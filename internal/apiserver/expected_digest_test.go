//go:build linux || (darwin && arm64)

package apiserver

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
)

// run --verify sends the verified disk digest with the name:tag: the daemon
// runs that tag (with its own manifest) only while it still names that disk.
func TestHandleRun_ExpectedDigest(t *testing.T) {
	e := newFaultEnv(t)
	disk := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(disk, []byte("verified disk"), 0o600))
	m, err := e.imgs.PutMove("app", "v1", image.Manifest{
		SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa, Created: time.Now().UTC(),
		// The host's own architecture: a macOS daemon refuses to run an
		// x86 image (what an empty architecture means) without emulation.
		Architecture: runtime.GOARCH,
		Config:       image.Config{Memory: "128M", CPUs: 1}, DiskSize: 13,
	}, disk)
	require.NoError(t, err)

	_, rpcErr := e.run(api.RunParams{Image: "app:v1", ExpectedDigest: "sha256:" + strings.Repeat("0", 64)})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "not the verified")
	_, rpcErr = e.run(api.RunParams{ImagePath: "/images/app.img", ExpectedDigest: m.DiskDigest})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "expected_digest applies only")

	info, rpcErr := e.run(api.RunParams{Image: "app:v1", ExpectedDigest: m.DiskDigest})
	require.Nil(t, rpcErr)

	// Listings show the name the image was run by, not its digest; the
	// VM's record still pins the digest.
	require.Equal(t, "app:v1", info.Image)
	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	require.Equal(t, m.DiskDigest, v.Cfg.ImageRef)
	listed, rpcErr := e.call("VM.Inspect", api.IDParams{ID: info.ID})
	require.Nil(t, rpcErr)
	require.Equal(t, "app:v1", listed.(api.VMDetail).Image)
}
