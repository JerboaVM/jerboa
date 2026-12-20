package main

import (
	"context"
	"fmt"
	"io"
	"strings"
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
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("logs: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()

			if follow {
				collector := newHintCollector(guestOutput(cmd.OutOrStdout(), raw))
				err := followLogs(cmd.Context(), client, args[0], collector)
				collector.PrintHints(cmd.ErrOrStderr())
				return err
			}

			resp, err := client.Logs(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("logs: %w", err)
			}
			fmt.Fprint(guestOutput(cmd.OutOrStdout(), raw), resp.Logs)
			// Explain known guest failure signatures (fork/exec attempts, missing
			// shared libraries...) so the user does not have to decode them.
			printNanosHints(cmd.ErrOrStderr(), resp.Logs, programEnded(cmd.Context(), client, args[0]))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false,
		"stream new serial output until the VM stops (Ctrl-C to detach)")
	cmd.Flags().BoolVar(&raw, "raw", false,
		"print the output unfiltered, terminal control sequences included")
	return cmd
}

// followLogs polls the VM's captured serial console and prints newly appended
// output until the VM stops or the context is canceled. The daemon keeps logs
// in a bounded ring buffer: once it is full every write drops older output, so
// what is new is found after the end of what was printed (logFollower).
func followLogs(ctx context.Context, client *api.Client, id string, out io.Writer) error {
	const pollInterval = 500 * time.Millisecond
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var follower logFollower
	for {
		resp, err := client.Logs(ctx, id)
		if err != nil {
			return fmt.Errorf("logs: %w", err)
		}
		if fresh := follower.next(resp.Start, resp.Logs); fresh != "" {
			fmt.Fprint(out, fresh)
		}

		// Stop following once the VM has exited (drain happened above).
		if info, err := client.Get(ctx, id); err == nil && info.State == "stopped" {
			return nil
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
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
// in all it captured (start): what is new is what follows the end of what was
// printed. When that does not tell (the daemon restarted, and its logs of the
// VM begin again; a daemon before v0.1.5, whose start is always 0, once its
// buffer is full), what is new is what follows the last part of what was
// printed, as far along as it is found; logs that do not hold it are printed
// whole.
type logFollower struct {
	seen int64  // where the end of what was printed is in all the output
	tail string // the end of what was printed
	end  int    // where tail ended in the last logs
}

func (f *logFollower) next(start int64, logs string) string {
	fresh := logs
	total := start + int64(len(logs))
	if f.tail != "" {
		if at := f.seen - start; at >= 0 && f.seen <= total && f.follows(logs[:at]) {
			fresh = logs[at:]
		} else if i := strings.LastIndex(logs[:min(f.end, len(logs))], f.tail); i >= 0 {
			fresh = logs[i+len(f.tail):]
		} else if i := strings.LastIndex(logs, f.tail); i >= 0 {
			fresh = logs[i+len(f.tail):]
		}
	}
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
