package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
)

func newImagesCmd(endpoint *string, outputFmt *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "images",
		Short: "List unikernel images stored by the daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := api.Dial(*endpoint)
			if err != nil {
				return fmt.Errorf("images: connect to daemon: %w", err)
			}
			defer func() { _ = client.Close() }()

			list, err := client.ImageList(cmd.Context())
			if err != nil {
				return fmt.Errorf("images: %w", err)
			}
			if *outputFmt == "json" {
				return printJSON(cmd.OutOrStdout(), list)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "DIGEST\tNAME\tTAG\tCREATED\tSIZE")
			for _, m := range list {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
					termField(shortDigest(m.DiskDigest)),
					termField(m.Name),
					termField(m.Tag),
					termField(m.Created),
					imageSize(m),
				)
			}
			return w.Flush()
		},
	}
	cmd.AddCommand(&cobra.Command{Use: "inspect <ref>", Short: "Inspect image platform and integrated packages", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := api.Dial(*endpoint)
		if err != nil {
			return err
		}
		defer client.Close()
		m, err := client.ImageGetWithKernel(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return printJSON(cmd.OutOrStdout(), m)
	}})
	cmd.AddCommand(&cobra.Command{Use: "recipe <ref>", Short: "Show the recipe that rebuilds an image's disk from its inputs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := api.Dial(*endpoint)
		if err != nil {
			return err
		}
		defer client.Close()
		raw, err := client.ImageRecipe(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("images recipe: %w", err)
		}
		return printJSON(cmd.OutOrStdout(), v)
	}})
	cmd.AddCommand(&cobra.Command{Use: "sbom <ref>", Short: "Show the CycloneDX SBOM of what an image contains", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := api.Dial(*endpoint)
		if err != nil {
			return err
		}
		defer client.Close()
		raw, err := client.ImageSBOM(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		// Indented in the document's own field order.
		var out bytes.Buffer
		if err := json.Indent(&out, raw, "", "  "); err != nil {
			return fmt.Errorf("images sbom: %w", err)
		}
		out.WriteByte('\n')
		if _, err := cmd.OutOrStdout().Write(out.Bytes()); err != nil {
			return fmt.Errorf("images sbom: %w", err)
		}
		return nil
	}})
	return cmd

}

func newRmiCmd(endpoint *string) *cobra.Command {
	return &cobra.Command{
		Use:   "rmi <ref>...",
		Short: "Remove one or more unikernel images from the daemon store",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, ref := range args {
				if strings.TrimSpace(ref) == "" {
					return fmt.Errorf("rmi: the image name is empty: a shell variable that is not set?")
				}
			}
			client, err := api.Dial(*endpoint)
			if err != nil {
				return fmt.Errorf("rmi: connect to daemon: %w", err)
			}
			defer func() { _ = client.Close() }()

			return eachNamed(cmd, "rmi", "images", args, func(ref string) error {
				if err := client.ImageRemove(cmd.Context(), ref); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), termField(ref))
				return nil
			})
		},
	}
}

func shortDigest(d string) string {
	if len(d) > 19 {
		return d[:19]
	}
	return d
}

// imageSize is the size shown for an image: what it occupies in the store.
// The disk's own length counts the free room the guest may write into, which
// a sparse disk does not store (an app of 6 MB on a 71 MB disk). A daemon
// that does not report the stored size gets the disk's length.
func imageSize(m api.ImageManifestResult) string {
	if m.StoredSize > 0 {
		return formatSize(m.StoredSize)
	}
	return formatSize(m.DiskSize)
}

func formatSize(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1fGB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%dB", b)
	}
}
