package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
)

func newRmCmd(socketPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "rm <id>...",
		Short: "Remove one or more stopped VMs",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("rm: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()

			return eachVM(cmd, "rm", args, func(id string) error {
				return client.Remove(cmd.Context(), id)
			})
		},
	}
}
