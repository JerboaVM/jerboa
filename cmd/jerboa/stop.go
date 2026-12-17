package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
)

func newStopCmd(socketPath *string) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "stop <id>...",
		Short: "Stop one or more running VMs (graceful by default)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("stop: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()

			return eachVM(cmd, "stop", args, func(id string) error {
				return client.Stop(cmd.Context(), id, force)
			})
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "send SIGKILL immediately")
	return cmd
}
