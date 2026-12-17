package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

// eachVM applies fn to every VM named in args, as docker stop and docker rm
// do: one that fails does not stop the others, each failure is reported on
// its own line, and the command fails when any did. With several VMs each
// one done is printed, so the user sees which succeeded.
func eachVM(cmd *cobra.Command, verb string, args []string, fn func(id string) error) error {
	if len(args) == 1 {
		if err := fn(args[0]); err != nil {
			return fmt.Errorf("%s: %w", verb, err)
		}
		return nil
	}
	failed := 0
	for _, id := range args {
		if err := fn(id); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Error: %s %s: %s\n", verb, termField(id), err)
			failed++
			continue
		}
		fmt.Fprintln(cmd.OutOrStdout(), termField(id))
	}
	if failed > 0 {
		return fmt.Errorf("%s: %d of %d VMs failed", verb, failed, len(args))
	}
	return nil
}
