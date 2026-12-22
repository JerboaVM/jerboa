package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
)

func newLogsCmd(socketPath *string) *cobra.Command {
	var follow, raw bool
	cmd := &cobra.Command{
		Use:   "logs <id>",
		Short: "Print captured serial console output for a VM",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if follow {
				collector := newHintCollector(guestOutput(cmd.OutOrStdout(), raw))
				dial := func() (logsClient, error) { return api.Dial(*socketPath) }
				err := followLogs(cmd.Context(), dial, args[0], collector, followReconnectWait)
				collector.PrintHints(cmd.ErrOrStderr())
				return err
			}

			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("logs: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()

			resp, err := client.Logs(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("logs: %w", err)
			}
			fmt.Fprint(guestOutput(cmd.OutOrStdout(), raw), resp.Logs)
			// Explain known guest failure signatures (fork/exec attempts, missing
			// shared libraries...) so the user does not have to decode them.
			printGuestHints(cmd.ErrOrStderr(), resp.Logs, programEnded(cmd.Context(), client, args[0]))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false,
		"stream new serial output until the VM stops (Ctrl-C to detach)")
	cmd.Flags().BoolVar(&raw, "raw", false,
		"print the output unfiltered, terminal control sequences included")
	return cmd
}

// logsClient is what followLogs asks of the daemon.
type logsClient interface {
	Logs(ctx context.Context, id string) (api.LogsResponse, error)
	Get(ctx context.Context, id string) (api.VMInfo, error)
	Close() error
}

// followReconnectWait is how long logs -f waits for a daemon that went away
// (restarted, or killed and started again) to answer again. A variable so
// tests can shorten it.
var followReconnectWait = 60 * time.Second

// followPollInterval is how often logs -f asks for the logs, and how often
// it tries to reach a daemon that went away.
var followPollInterval = 500 * time.Millisecond

// followLogs polls the VM's captured serial console and prints newly appended
// output until the VM stops or the context is canceled. The daemon keeps logs
// in a bounded ring buffer: once it is full every write drops older output, so
// what is new is found after the end of what was printed (logFollower).
//
// A daemon that goes away (it restarts, or is killed and started again) takes
// the VMs over when it is back: following goes on with it, after what was
// printed, once it answers again, within wait. A VM the daemon no longer
// knows ends following with an error.
func followLogs(ctx context.Context, dial func() (logsClient, error), id string, out io.Writer, wait time.Duration) error {
	ticker := time.NewTicker(followPollInterval)
	defer ticker.Stop()

	client, err := dial()
	if err != nil {
		return fmt.Errorf("logs: connect to daemon: %w", err)
	}
	defer func() { _ = client.Close() }()

	var follower logFollower
	reconnected := false
	var lostSince time.Time // when the daemon last stopped answering; zero while it answers
	answered := false       // a daemon that fails the first call did not restart
	for {
		err := followOnce(ctx, client, id, &follower, out)
		switch {
		case err == nil:
			lostSince, answered = time.Time{}, true
		case errors.Is(err, errFollowDone):
			return nil
		case ctx.Err() != nil:
			return nil
		case !answered || !daemonGone(err):
			// The daemon answered: with an error (a VM it does not know),
			// or with something that is not an answer.
			if reconnected {
				return fmt.Errorf("logs: after the daemon restarted: %w", err)
			}
			return fmt.Errorf("logs: %w", err)
		default:
			// The daemon went away: wait for the next one, for at most wait
			// in all (a daemon that takes connections but never answers
			// counts as gone).
			if lostSince.IsZero() {
				lostSince = time.Now()
			}
			_ = client.Close()
			next, derr := redial(ctx, dial, lostSince.Add(wait))
			if next == nil {
				if ctx.Err() != nil {
					return nil
				}
				if derr == nil {
					derr = err
				}
				return fmt.Errorf("logs: lost the daemon, and it did not answer again within %s: %w", wait, derr)
			}
			client, reconnected = next, true
			continue
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// errFollowDone ends following: the VM has stopped and all it printed was.
var errFollowDone = errors.New("the VM stopped")

// followOnce prints what is new in the VM's logs, and says when it stopped.
func followOnce(ctx context.Context, client logsClient, id string, f *logFollower, out io.Writer) error {
	resp, err := client.Logs(ctx, id)
	if err != nil {
		return err
	}
	if fresh := f.next(resp.Run, resp.Start, resp.Logs); fresh != "" {
		fmt.Fprint(out, fresh)
	}
	// Stop following once the VM has exited (drain happened above).
	info, err := client.Get(ctx, id)
	if err != nil {
		return err
	}
	if info.State == "stopped" {
		return errFollowDone
	}
	return nil
}

// daemonGone reports whether err is the connection to the daemon ending or
// failing, as when the daemon restarts or is killed, rather than an answer
// of its own.
func daemonGone(err error) bool {
	var rpcErr *api.RPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	var opErr *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.As(err, &opErr) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

// redial dials the daemon until it answers, or until deadline. It returns
// nil once ctx is done, or with the last failure (nil when it was not tried)
// once deadline has passed.
func redial(ctx context.Context, dial func() (logsClient, error), deadline time.Time) (logsClient, error) {
	var last error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the daemon: %w", ctx.Err())
		case <-time.After(followPollInterval):
		}
		c, err := dial()
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// programEnded reports whether the VM's program has stopped. When the state
// cannot be read it answers false, which only holds back the hints that
// healthy programs can trigger too.
func programEnded(ctx context.Context, client *api.Client, id string) bool {
	info, err := client.Get(ctx, id)
	if err != nil {
		return false
	}
	return info.State == "stopped"
}

// followTailSize is how much of what it printed logFollower looks for in the
// next logs.
const followTailSize = 4096

// logFollower tells what is new in each logs of a VM it is given. Their
// length alone does not: once the daemon's ring buffer is full, its length
// stays about the same while older output is dropped from its front (up to
// a line break, so it may even shrink). The daemon says where the logs start
// in all it captured (start), counted in a run that a daemon taking the VM
// over after a restart goes on with: what is new is what follows the end of
// what was printed, and when the logs start after it (the guest printed more
// than the daemon keeps between two polls, or while no daemon ran) they are
// all new. When the count does not tell (another run: the VM's VMM was
// launched by a daemon before v0.1.5, or the console file could not be
// followed across the restart; a daemon before v0.1.5, whose start is always
// 0, once its buffer is full), what is new is what follows the last part of
// what was printed, as far along as it is found; logs that do not hold it are
// printed whole.
type logFollower struct {
	run  string // the run seen counts in
	seen int64  // where the end of what was printed is in all the output
	tail string // the end of what was printed
	end  int    // where tail ended in the last logs
}

func (f *logFollower) next(run string, start int64, logs string) string {
	if logs == "" {
		// Nothing to tell from: a daemon that has just started answers
		// before it has taken the VM over and read its console back.
		return ""
	}
	fresh := logs
	total := start + int64(len(logs))
	sameRun := run != "" && run == f.run
	if f.tail != "" {
		at := f.seen - start
		switch {
		case sameRun && at >= 0 && f.seen <= total:
			// Counted alike: what the logs hold up to there may differ from
			// what was printed (the notes of an earlier daemon are not in the
			// console file a new one reads back), but where it ends does not.
			fresh = logs[at:]
		case at >= 0 && f.seen <= total && f.follows(logs[:at]):
			fresh = logs[at:]
		case sameRun && f.seen < start:
			// All of it follows what was printed.
		default:
			if i := strings.LastIndex(logs[:min(f.end, len(logs))], f.tail); i >= 0 {
				fresh = logs[i+len(f.tail):]
			} else if i := strings.LastIndex(logs, f.tail); i >= 0 {
				fresh = logs[i+len(f.tail):]
			}
		}
	}
	f.run = run
	f.seen = total
	f.end = len(logs)
	f.tail = logs[max(0, len(logs)-followTailSize):]
	return fresh
}

// follows reports whether before, what the logs hold up to where what was
// printed should end, ends as what was printed did.
func (f *logFollower) follows(before string) bool {
	k := min(len(f.tail), len(before))
	return before[len(before)-k:] == f.tail[len(f.tail)-k:]
}
