//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVMMWatch(t *testing.T) {
	n, ok := 2, true
	w := &vmmWatch{root: 1, count: func(int) (int, bool) { return n, ok }}
	now := time.Now()
	step := func() bool { now = now.Add(vmmCheckEvery); return w.lost(now) }

	require.False(t, step(), "two VMM processes: alive")
	n = 1
	require.False(t, step(), "one gone: not yet, the supervisor may still report it")
	n = 2
	require.False(t, step(), "back to two (a restore replaced its VMM): alive")
	n = 1
	for elapsed := time.Duration(0); elapsed < vmmGrace; elapsed += vmmCheckEvery {
		require.False(t, step(), "within the grace at %s", elapsed)
	}
	require.True(t, step(), "fewer for longer than the grace: lost")

	ok = false
	w = &vmmWatch{root: 1, count: func(int) (int, bool) { return 0, ok }}
	for i := 0; i < 20; i++ {
		require.False(t, step(), "a tree that cannot be read never reports a loss")
	}
	require.False(t, (*vmmWatch)(nil).lost(now))
}

// A VM whose VMM process died while its supervisor goes on reporting the
// guest running (Spark's relay outlived the VMM) is stopped as a failure:
// the console reader is told, and the restart policy applies.
func TestFaults_VMMGoneWhileSupervisorRuns(t *testing.T) {
	var alive atomic.Int32
	alive.Store(2)
	spawns := &spawnCounter{next: func(int32) CommandFunc { return fakeVMM("block") }}
	store := NewMemoryStore()
	mgr := newFakeSparkManager(t, spawns.cmd, WithFCStore(store))
	mgr.countVMMs = func(int) (int, bool) { return int(alive.Load()), true }
	cfg := faultCfg(t)
	cfg.Attach = true
	cfg.Restart = RestartConfig{Policy: RestartOnFailure, MaxRetries: 1}
	v, err := mgr.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	t.Cleanup(func() { _ = mgr.Kill(context.Background(), v.ID) })
	session := v.AttachSession()

	time.Sleep(2 * vmmCheckEvery) // the watch sees both VMM processes
	alive.Store(1)                // the VMM is killed; the relay lives on
	select {
	case <-session.Done:
	case <-time.After(vmmGrace + 10*time.Second):
		t.Fatal("the VM is still running although its VMM is gone")
	}
	_, err = io.ReadAll(session.Reader)
	require.ErrorIs(t, err, errVMMGone, "the console reader must end with the failure, so attach exits non-zero")

	alive.Store(2) // the restarted VM's VMM
	require.Eventually(t, func() bool {
		got, err := store.Get(v.ID)
		return err == nil && got.GetState() == StateRunning && got.GetRestartCount() == 1
	}, 30*time.Second, 20*time.Millisecond, "on-failure must restart the VM, under its ID")
	assert.Equal(t, int32(2), spawns.n.Load())
}
