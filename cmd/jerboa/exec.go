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
period, as with jerboa stop); SIGKILL kills the VM at once (jerboa kill). Every
other signal is passed to the program, and the VM keeps running whatever the
program does with it: SIGHUP to reload a configuration, for example.

Signals are named (SIGHUP, HUP) or numbered as Linux numbers them, 1-64, on
every host: the program in the VM sees Linux numbers.`,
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
