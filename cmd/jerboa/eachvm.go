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
	return eachNamed(cmd, verb, "VMs", args, func(id string) error {
		if err := fn(id); err != nil {
			return err
		}
		if len(args) > 1 {
			fmt.Fprintln(cmd.OutOrStdout(), termField(id))
		}
		return nil
	})
}

// eachNamed applies fn to every name in args (VMs, networks, volumes): one
// that fails does not stop the others, each failure is reported on its own
// line, and the command fails when any did, saying how many of the plural
// failed. fn prints what it did.
func eachNamed(cmd *cobra.Command, verb, plural string, args []string, fn func(name string) error) error {
	if len(args) == 1 {
		if err := fn(args[0]); err != nil {
			return fmt.Errorf("%s: %w", verb, err)
		}
		return nil
	}
	failed := 0
	for _, name := range args {
		if err := fn(name); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Error: %s %s: %s\n", verb, termField(name), err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%s: %d of %d %s failed", verb, failed, len(args), plural)
	}
	return nil
}
