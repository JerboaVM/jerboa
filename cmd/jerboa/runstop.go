package main

import (
	"context"
	"fmt"
	"io"
	"os"
)

// stopOnInterrupt makes an interrupt (Ctrl-C) or SIGTERM stop the VM of a
// `run --attach --rm` instead of only leaving it. The first signal from sigs
// asks the daemon to stop the VM (stop), and the console goes on streaming
// the guest's shutdown until the VM ends. A second signal, or a stop request
// that fails, ends the returned context, which ends the attach at once: the
// daemon then stops the VM itself, as it does for any such client that goes
// away without a word. The returned function ends the watch.
func stopOnInterrupt(parent context.Context, sigs <-chan os.Signal, stderr io.Writer, vm string, stop func(context.Context) error) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	quit := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-sigs:
		case <-quit:
			return
		}
		fmt.Fprintf(stderr, "\nstopping %s (interrupt again to leave without waiting)\n", vm)
		failed := make(chan struct{})
		go func() {
			if err := stop(ctx); err != nil && ctx.Err() == nil {
				fmt.Fprintf(stderr, "warning: stop %s: %v; the daemon stops it once this command has left\n", vm, err)
				close(failed)
			}
		}()
		select {
		case <-sigs:
		case <-failed:
		case <-quit:
			return
		}
		cancel()
	}()
	return ctx, func() {
		close(quit)
		<-finished
		cancel()
	}
}
