package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

// newRemovedPkgCmd registers a hidden `pkg` command that tells users migrating
// from pre-0.1.0 releases what replaces `jerboa pkg` and each of its removed
// subcommands. Because Hidden is true, it does not appear in `jerboa --help`.
func newRemovedPkgCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "pkg",
		Hidden:             true,
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		Args:               cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			sub := ""
			if len(args) > 0 {
				sub = args[0]
			}
			switch sub {
			case "from-docker":
				return fmt.Errorf("jerboa pkg from-docker was removed in 0.1.0; use 'jerboa import <docker-image> --name <image>' instead")
			case "create":
				return fmt.Errorf("jerboa pkg create was removed in 0.1.0; build an image with lang = \"raw\" and [[copy]] in unikernel.toml instead")
			case "push":
				return fmt.Errorf("jerboa pkg push was removed in 0.1.0; use 'jerboa push <image>' instead")
			case "load":
				return fmt.Errorf("jerboa pkg load was removed in 0.1.0; use 'jerboa pull <image>' and 'jerboa run <image>' instead")
			case "list", "ls", "search", "get", "remove", "rm":
				return fmt.Errorf("jerboa pkg %s was removed in 0.1.0 (Jerboa uses images only); use 'jerboa pull', 'jerboa images', 'jerboa rmi' and 'from' in unikernel.toml instead", sub)
			default:
				return fmt.Errorf("jerboa pkg was removed in 0.1.0 (Jerboa uses images only); use 'jerboa pull', 'jerboa import', 'from' in unikernel.toml, or '--seed-image' for volumes")
			}
		},
	}
}
