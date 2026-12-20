//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/vm/vmtest"
)

// slowStopStore holds every record of a stopped VM until the test lets it
// through, as a slow disk does, and keeps what it recorded.
type slowStopStore struct {
	vm.Store
	entered chan string
	proceed chan struct{}
	mu      sync.Mutex
	stopped map[string]bool
}

func (s *slowStopStore) Save(v *vm.VM) error {
	if v.GetState() != vm.StateStopped {
		return s.Store.Save(v)
	}
	s.entered <- v.ID
	<-s.proceed
	err := s.Store.Save(v)
	s.mu.Lock()
	s.stopped[v.ID] = true
	s.mu.Unlock()
	return err
}

func (s *slowStopStore) recorded(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped[id]
}

// A daemon that stops does not return from StopVMsOnShutdown, and so does
// not exit, before the stopped state of every VM it stopped is recorded: a
// daemon that exited sooner left a VM recorded as stopping, with the
// temporary file of the cut-short write beside it, which the next daemon
// reported as stopped by a recovery. A --rm VM is removed after its record.
func TestStopVMsOnShutdownWaitsForTheStoppedRecords(t *testing.T) {
	outliving(t, true)
	kernel, err := vmtest.WriteKernel(t.TempDir())
	require.NoError(t, err)
	store := &slowStopStore{Store: vm.NewMemoryStore(), entered: make(chan string, 2), proceed: make(chan struct{}), stopped: map[string]bool{}}
	mgr := vm.NewFirecrackerManager("fake-spark", kernel,
		vm.WithFCCommandFunc(vmtest.Command("block")), vm.WithFCDiskDir(t.TempDir()), vm.WithFCStore(store))
	s := &Server{mgr: mgr}
	ctx := context.Background()
	start := func(name string, rm bool) *vm.VM {
		image := filepath.Join(t.TempDir(), "test.img")
		require.NoError(t, os.WriteFile(image, []byte("a root filesystem"), 0o600))
		v, err := mgr.Create(ctx, vm.Config{Name: name, AutoRemove: rm, ImagePath: image, Memory: "256M", ImageKernel: "jerboa", Architecture: runtime.GOARCH})
		require.NoError(t, err)
		require.NoError(t, mgr.Start(ctx, v.ID))
		return v
	}
	plain := start("plain", false)
	rm := start("rm", true)

	returned := make(chan struct{})
	go func() { s.StopVMsOnShutdown(ctx, false); close(returned) }()
	for range 2 {
		select {
		case <-store.entered:
		case <-time.After(30 * time.Second):
			close(store.proceed)
			t.Fatal("the stopped VMs were never recorded")
		}
	}
	select {
	case <-returned:
		close(store.proceed)
		t.Fatal("StopVMsOnShutdown returned before the stopped VMs were recorded")
	default:
	}
	close(store.proceed)
	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		t.Fatal("StopVMsOnShutdown never returned")
	}
	assert.True(t, store.recorded(plain.ID))
	assert.True(t, store.recorded(rm.ID))
	got, err := store.Get(plain.ID)
	require.NoError(t, err)
	assert.Equal(t, vm.StateStopped, got.GetState())
	_, err = store.Get(rm.ID)
	assert.Error(t, err, "a VM run with --rm is removed once recorded stopped")
}
