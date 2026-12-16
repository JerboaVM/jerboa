package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
)

func newDNSCmd(socketPath, outputFmt *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dns",
		Short: "Resolve and inspect internal DNS records",
	}
	cmd.AddCommand(newDNSResolveCmd(socketPath, outputFmt), newDNSListCmd(socketPath, outputFmt), newDNSResolveAllCmd(socketPath, outputFmt))
	return cmd
}

func newDNSResolveCmd(socketPath, outputFmt *string) *cobra.Command {
	var network string
	cmd := &cobra.Command{
		Use:   "resolve <name>",
		Short: "Resolve a service/VM name to an IP",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("dns resolve: connect to daemon: %w", err)
			}
			defer func() {
				_ = client.Close()
			}()

			rec, err := client.DNSResolve(cmd.Context(), args[0], network)
			if err != nil {
				return fmt.Errorf("dns resolve: %w", err)
			}
			if *outputFmt == "json" {
				return printJSON(cmd.OutOrStdout(), rec)
			}

			return printDNSRecords(cmd.OutOrStdout(), []api.DNSRecord{rec})
		},
	}
	cmd.Flags().StringVar(&network, "network", "", "network scope for resolution")
	return cmd
}

func newDNSListCmd(socketPath, outputFmt *string) *cobra.Command {
	var network string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List resolvable internal DNS records",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("dns list: connect to daemon: %w", err)
			}
			defer func() {
				_ = client.Close()
			}()

			recs, err := client.DNSList(cmd.Context(), network)
			if err != nil {
				return fmt.Errorf("dns list: %w", err)
			}
			if *outputFmt == "json" {
				return printJSON(cmd.OutOrStdout(), recs)
			}

			return printDNSRecords(cmd.OutOrStdout(), recs)
		},
	}
	cmd.Flags().StringVar(&network, "network", "", "filter by network")
	return cmd
}

func newDNSResolveAllCmd(socketPath, outputFmt *string) *cobra.Command {
	var network string
	cmd := &cobra.Command{
		Use:   "resolve-all <name>",
		Short: "Resolve all IPs for a service/VM name (round-robin DNS)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("dns resolve-all: connect to daemon: %w", err)
			}
			defer func() {
				_ = client.Close()
			}()

			recs, err := client.DNSResolveAll(cmd.Context(), args[0], network)
			if err != nil {
				return fmt.Errorf("dns resolve-all: %w", err)
			}
			if *outputFmt == "json" {
				return printJSON(cmd.OutOrStdout(), recs)
			}

			return printDNSRecords(cmd.OutOrStdout(), recs)
		},
	}
	cmd.Flags().StringVar(&network, "network", "", "network scope for resolution")
	return cmd
}

// printDNSRecords writes records as a table. Names, networks and VM IDs come
// from the daemon, which stores VM names as their clients gave them.
func printDNSRecords(out io.Writer, recs []api.DNSRecord) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tALIASES\tNETWORK\tIP\tVM")
	for _, rec := range recs {
		aliases := "-"
		if len(rec.Aliases) > 0 {
			aliases = strings.Join(rec.Aliases, ",")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", termField(rec.Name), termField(aliases), termField(rec.Network), termField(rec.IP), termField(rec.VMID))
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("write dns records: %w", err)
	}
	return nil
}
