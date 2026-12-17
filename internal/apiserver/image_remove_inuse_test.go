//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/vm"
)

func putRemoveTestImage(t *testing.T, e *faultEnv, name, tag, content string) image.Manifest {
	t.Helper()
	disk := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(disk, []byte(content), 0o600))
	m, err := e.imgs.PutMove(name, tag, image.Manifest{
		SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa, Created: time.Now().UTC(),
		Architecture: runtime.GOARCH, Config: image.Config{Memory: "128M", CPUs: 1}, DiskSize: int64(len(content)),
	}, disk)
	require.NoError(t, err)
	return m
}

func (e *faultEnv) rmi(ref string) error {
	_, rpcErr := e.s.handleImageRemove(rawParams(e.t, map[string]string{"ref": ref}))
	if rpcErr != nil {
		return fmt.Errorf("%s", rpcErr.Message)
	}
	return nil
}

// rmi of a tag another tag of the same disk keeps is allowed while a VM
// runs that other tag; the tag the VM runs, or the disk it runs by digest,
// is refused.
func TestImageRemoveRefusesOnlyWhatAVMUses(t *testing.T) {
	e := newFaultEnv(t)
	m := putRemoveTestImage(t, e, "app", "v1", "app disk")
	_, err := e.imgs.Tag("app:v1", "app", "v2")
	require.NoError(t, err)
	_, err = e.mgr.Create(context.Background(), vm.Config{ImagePath: "/tmp/a.img", ImageRef: "app:v1", Memory: "128M", Name: "web"})
	require.NoError(t, err)

	require.NoError(t, e.rmi("app:v2"), "a tag no VM runs, of a disk another tag keeps")
	require.ErrorContains(t, e.rmi("app:v1"), "in use by VM web")
	require.ErrorContains(t, e.rmi(m.DiskDigest), "in use by VM web")

	// A VM run by digest keeps the disk, not each tag of it.
	e2 := newFaultEnv(t)
	m2 := putRemoveTestImage(t, e2, "app", "v1", "app disk")
	_, err = e2.imgs.Tag("app:v1", "app", "v2")
	require.NoError(t, err)
	_, err = e2.mgr.Create(context.Background(), vm.Config{ImagePath: "/tmp/a.img", ImageRef: m2.DiskDigest, Memory: "128M"})
	require.NoError(t, err)
	require.NoError(t, e2.rmi("app:v1"))
	require.Error(t, e2.rmi("app:v2"), "the last tag takes the disk the VM runs")
}

// A digest prefix that names more than one image says so, not "not found".
func TestImageRemoveAmbiguousPrefix(t *testing.T) {
	e := newFaultEnv(t)
	seen := map[byte]string{}
	var prefix string
	for i := 0; prefix == ""; i++ {
		m := putRemoveTestImage(t, e, "img", fmt.Sprint(i), fmt.Sprint("disk ", i))
		c := m.DiskDigest[len("sha256:")]
		if _, ok := seen[c]; ok {
			prefix = "sha256:" + string(c)
		}
		seen[c] = m.DiskDigest
	}
	err := e.rmi(prefix)
	require.ErrorContains(t, err, "more than one image")
	require.NotContains(t, err.Error(), "not found")
}
