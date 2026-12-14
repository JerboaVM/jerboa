package durable

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Holders of the same lock file take turns: a count read, changed and
// written back under the lock loses no increment.
func TestLockSerializesHolders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.lock")
	const n = 16
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		held, peak int
		// Loaded and stored separately: only the file lock keeps an
		// increment from being lost.
		count atomic.Int64
	)
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := Lock(path)
			if err != nil {
				errs <- err
				return
			}
			defer unlock()
			mu.Lock()
			held++
			peak = max(peak, held)
			mu.Unlock()
			c := count.Load()
			count.Store(c + 1)
			mu.Lock()
			held--
			mu.Unlock()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, 1, peak, "two holders at once")
	require.Equal(t, int64(n), count.Load())
}
