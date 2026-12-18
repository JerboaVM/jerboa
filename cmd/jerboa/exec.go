package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
)

func newExecCmd(socketPath *string) *cobra.Command {
	var sig string
	cmd := &cobra.Command{
		Use:   "exec <id>",
		Short: "Send a signal to the program in a running VM",
		Long: `Send a signal to the program in a running VM.

SIGTERM and SIGINT stop the VM in order (the program gets SIGTERM and a grace
period, as with jerboa stop); SIGKILL kills the VM at once (jerboa stop
--force). Every other signal is passed to the program, and what it does is
up to the program: SIGUSR1 to rotate a log file, or SIGHUP to reload a
configuration, for a program that handles it in a single process. The VM
keeps running only while the program does: a program that does not handle
the signal is ended by it, as Linux does by default for SIGHUP, SIGUSR1,
SIGUSR2 and most others, and the VM stops with it. Check an image's
documentation first: a server that reloads by restarting worker processes
(nginx, for one) cannot do that in a unikernel.

Signals are named (SIGHUP, HUP) or numbered as Linux numbers them, 1-64, on
every host: the program in the VM sees Linux numbers.`,
		Example: `  # a program of your own that reopens its log file on SIGUSR1
  jerboa exec myapp --signal SIGUSR1
  # stop the VM in order, as jerboa stop does
  jerboa exec myapp --signal 15`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("exec: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()

			if err := client.Signal(cmd.Context(), args[0], sig); err != nil {
				return fmt.Errorf("exec: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sig, "signal", "SIGTERM", "signal to send: a name or a Linux signal number (1-64)")
	return cmd
}
