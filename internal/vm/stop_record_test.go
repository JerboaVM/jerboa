//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// gatedStopStore holds the record of a VM's stopped state until the test
// lets it through, the way a slow disk or a full fsync queue holds it.
type gatedStopStore struct {
	Store
	entered chan struct{}
	proceed chan struct{}
	once    sync.Once
	saved   atomic.Bool
}

func newGatedStopStore() *gatedStopStore {
	return &gatedStopStore{Store: NewMemoryStore(), entered: make(chan struct{}), proceed: make(chan struct{})}
}

func (s *gatedStopStore) Save(v *VM) error {
	if v.GetState() != StateStopped {
		return s.Store.Save(v)
	}
	s.once.Do(func() { close(s.entered) })
	<-s.proceed
	err := s.Store.Save(v)
	s.saved.Store(true)
	return err
}

// requireDoneWaitsForTheRecord checks that v's done channel stays open while
// the store is still writing the stopped state, and closes once it is
// written: whoever waits on Done (the daemon stopping its VMs before it
// exits, among others) must find the stopped state on disk.
func requireDoneWaitsForTheRecord(t *testing.T, s *gatedStopStore, done <-chan struct{}) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped state was never recorded")
	}
	select {
	case <-done:
		close(s.proceed)
		t.Fatal("done closed before the stopped state was recorded")
	default:
	}
	close(s.proceed)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("done never closed after the stopped state was recorded")
	}
	require.True(t, s.saved.Load(), "done closed before the record finished")
}

// The monitor of a VM the daemon started records it stopped before it closes
// done.
func TestMonitorRecordsStoppedBeforeDone(t *testing.T) {
	store := newGatedStopStore()
	mgr := newFakeSparkManager(t, fakeVMM("block"), WithFCStore(store))
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	done := v.Done()

	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Stop(context.Background(), v.ID) }()
	requireDoneWaitsForTheRecord(t, store, done)
	require.NoError(t, <-stopped)
	require.Equal(t, StateStopped, v.GetState())
}

// The monitor of a VM taken over from the previous daemon does the same.
func TestAdoptMonitorRecordsStoppedBeforeDone(t *testing.T) {
	isolateRuntimeDir(t)
	store := newGatedStopStore()
	v, err := store.Create(Config{})
	require.NoError(t, err)
	// A process that has exited stands for the adopted VMM.
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	require.NoError(t, cmd.Run())
	v.mu.Lock()
	v.State = StateRunning
	v.pid = cmd.Process.Pid
	done := v.done
	v.mu.Unlock()

	go adoptMonitor(store, v)
	requireDoneWaitsForTheRecord(t, store, done)
	require.Equal(t, StateStopped, v.GetState())
}

// stopAndRecord closes the done of the run it stopped, even when record
// renews it (a snapshot restore can begin as soon as the VM is stopped).
func TestStopAndRecordClosesTheDoneOfItsRun(t *testing.T) {
	v := &VM{ID: "v", State: StateRunning, done: make(chan struct{})}
	first := v.done
	require.NoError(t, v.stopAndRecord(func() { require.NoError(t, v.beginRestore()) }))
	<-first
	select {
	case <-v.Done():
		t.Fatal("the renewed done of the next run was closed")
	default:
	}

	// An invalid edge changes nothing and records nothing.
	recorded := false
	stopped := &VM{ID: "s", State: StateCreated, done: make(chan struct{})}
	require.ErrorIs(t, stopped.stopAndRecord(func() { recorded = true }), ErrInvalidTransition)
	require.False(t, recorded)
	require.Equal(t, StateCreated, stopped.GetState())
}

// A daemon that died in the middle of a record leaves the temporary file of
// that write in the VM's directory; the next daemon removes it, and a
// directory left with nothing else in it (the first record of a VM was cut
// short) goes too. The VM itself keeps its last complete record.
func TestFileStoreRestoreRemovesInterruptedWrites(t *testing.T) {
	dir := t.TempDir()
	s1 := NewFileStore(dir)
	require.NoError(t, s1.Restore())
	v, err := s1.Create(Config{ImagePath: "test.img", Memory: "256M"})
	require.NoError(t, err)
	require.NoError(t, v.transition(StateStarting))
	require.NoError(t, v.transition(StateRunning))
	require.NoError(t, v.transition(StateStopping))
	require.NoError(t, v.transition(StateStopped))
	require.NoError(t, s1.Save(v))
	tmp := filepath.Join(dir, v.ID, ".state.json.tmp-123456")
	require.NoError(t, os.WriteFile(tmp, nil, 0o600))
	orphan := filepath.Join(dir, "0123456789ab")
	require.NoError(t, os.Mkdir(orphan, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(orphan, ".state.json.tmp-654321"), nil, 0o600))

	s2 := NewFileStore(dir)
	require.NoError(t, s2.Restore())
	got, err := s2.Get(v.ID)
	require.NoError(t, err)
	require.Equal(t, StateStopped, got.GetState())
	require.False(t, got.DaemonRecovered)
	require.NoFileExists(t, tmp)
	require.NoDirExists(t, orphan)
	require.Len(t, s2.List(), 1)
}
