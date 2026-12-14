package durable

import (
	"fmt"
	"os"
)

// Lock takes an exclusive lock on the file at path, creating it if needed,
// and waits for any other process or goroutine that holds it. The returned
// function releases the lock. Stores that read a file, change it and write it
// back whole hold the lock of a file beside it for the whole read, change and
// write, so two processes never overwrite each other's change with a copy
// read before it.
func Lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the caller names its own lock file
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	// Closing the file releases the lock.
	return func() { _ = f.Close() }, nil
}
