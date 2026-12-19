package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
)

// stopOnInterrupt makes an interrupt (Ctrl-C) or SIGTERM stop the VM of a
// `run --attach --rm` instead of only leaving it. The first signal from sigs
// asks the daemon to stop the VM (stop), and the console goes on streaming
// the guest's shutdown until the VM ends. A second signal, or a stop request
// that fails, ends the returned context, which ends the attach at once: the
// daemon then stops the VM itself, as it does for any such client that goes
// away without a word. The returned end function ends the watch, and left
// reports the signal that made the command leave (nil if none did).
func stopOnInterrupt(parent context.Context, sigs <-chan os.Signal, stderr io.Writer, vm string, stop func(context.Context) error) (ctx context.Context, end func(), left func() os.Signal) {
	ctx, cancel := context.WithCancel(parent)
	var leftBy leaveSignal
	quit := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		var first os.Signal
		select {
		case first = <-sigs:
		case <-quit:
			return
		}
		fmt.Fprintf(stderr, "\nstopping %s (interrupt again to leave without waiting)\n", vm)
		failed := make(chan struct{})
		go func() {
			if err := stop(ctx); err != nil && ctx.Err() == nil {
				fmt.Fprintf(stderr, "warning: stop %s: %v\n", vm, err)
				close(failed)
			}
		}()
		select {
		case sig := <-sigs:
			leftBy.set(sig)
		case <-failed:
			leftBy.set(first)
		case <-quit:
			return
		}
		cancel()
	}()
	return ctx, func() {
		close(quit)
		<-finished
		cancel()
	}, leftBy.get
}

// leaveOnInterrupt is the watch of a `run --attach` without --rm: the first
// interrupt or SIGTERM ends the returned context, and so the attach, and the
// VM goes on running. left reports the signal (nil if none came).
func leaveOnInterrupt(parent context.Context, sigs <-chan os.Signal) (ctx context.Context, end func(), left func() os.Signal) {
	ctx, cancel := context.WithCancel(parent)
	var leftBy leaveSignal
	quit := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case sig := <-sigs:
			leftBy.set(sig)
			cancel()
		case <-quit:
		}
	}()
	return ctx, func() {
		close(quit)
		<-finished
		cancel()
	}, leftBy.get
}

// leaveSignal holds the signal that made an attached run leave.
type leaveSignal struct {
	mu  sync.Mutex
	sig os.Signal
}

func (l *leaveSignal) set(sig os.Signal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sig = sig
}

func (l *leaveSignal) get() os.Signal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sig
}

// leftAttach is how `run --attach` ends when the user made it leave: one
// line that says what becomes of the VM, instead of the error of the attach
// that was cut short, and the status of a command ended by that signal
// (130 for Ctrl-C, 143 for SIGTERM).
func leftAttach(stderr io.Writer, vm string, rm bool, sig os.Signal) error {
	if rm {
		fmt.Fprintf(stderr, "\nleft %s: the daemon stops it and removes it\n", vm)
	} else {
		fmt.Fprintf(stderr, "\nleft %s: it keeps running (jerboa logs %s, jerboa stop %s)\n", vm, vm, vm)
	}
	return exitStatus(signalStatus(sig))
}

// signalStatus is the shell's status for a command ended by sig: 128 plus
// the signal number.
func signalStatus(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 128 + int(syscall.SIGINT)
}
