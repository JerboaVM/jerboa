package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/builder"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/volume"
)

func newVolumeCmd(endpoint *string, storePath *string, outputFmt *string, verbose *bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "volume",
		Short: "Manage persistent volumes",
	}
	cmd.AddCommand(
		newVolumeCreateCmd(endpoint, verbose),
		newVolumeLsCmd(endpoint, outputFmt),
		newVolumeRmCmd(endpoint),
		newVolumeInspectCmd(endpoint),
		newVolumeSeedCmd(endpoint, verbose),
		newVolumeMigrateCmd(endpoint, storePath),
	)
	return cmd
}

func newVolumeMigrateCmd(endpoint, storePath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "migrate <name>",
		Short: "Copy a stopped legacy local volume into the daemon's store",
		Long:  "Copy a legacy client-owned volume into the daemon's store. Stop all VMs using the source first. The source is preserved and an existing destination is never overwritten.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := volume.NewStore(volumeStorePath(*storePath))
			if err != nil {
				return err
			}
			v, err := store.Get(args[0])
			if err != nil {
				return err
			}
			f, err := os.Open(v.DiskPath)
			if err != nil {
				return fmt.Errorf("open migration source: %w", err)
			}
			defer func() { _ = f.Close() }()
			info, err := f.Stat()
			if err != nil {
				return fmt.Errorf("stat migration source: %w", err)
			}
			client, err := api.Dial(*endpoint)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			vms, err := client.List(cmd.Context())
			if err != nil {
				return err
			}
			for _, vm := range vms {
				detail, err := client.Inspect(cmd.Context(), vm.ID)
				if err != nil {
					return err
				}
				for _, mount := range detail.Volumes {
					if mount.DiskPath == v.DiskPath {
						return fmt.Errorf("volume is referenced by VM %s; remove the VM before migrating", vm.ID)
					}
				}
			}
			label := v.Label
			if label == "" {
				label = volume.SanitizeLabel(v.ID)
			}
			_, err = client.VolumeImport(cmd.Context(), api.VolumeImportParams{Name: v.ID, Label: label, SizeBytes: info.Size()}, f)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), v.ID)
			return nil
		},
	}
}

// newVolumeSeedCmd populates a volume with an initialized filesystem taken from
// one or more packages — e.g. a database's pre-initialized data directory — so
// the data persists across VM lifecycles. The files are resolved from --pkg,
// optionally narrowed to a subtree with --src (whose contents become the volume
// root), streamed to the daemon, and written into the volume's disk with mkfs.
func newVolumeSeedCmd(endpoint *string, verbose *bool) *cobra.Command {
	var (
		pkgs      []string
		pkgSource string
		src       string
		fromDir   string
	)
	cmd := &cobra.Command{
		Use:   "seed <name>",
		Short: "Populate a volume with initialized data from a package",
		Long: `Seed an existing volume with files from one or more packages.

Use this to make a database persistent: a package such as postgresql (from
the jerboa source) ships an initialized data directory (initdb cannot run
inside a unikernel),
which can be written onto a volume once and then mounted, so the cluster
survives recreating the VM.

  jerboa volume create pgdata --size 1G
  jerboa volume seed pgdata --pkg postgresql:18.7 --pkg-source jerboa --src /var/lib/postgresql/data
  jerboa run postgresql -v pgdata:/var/lib/postgresql/data --network pgnet -p 5432:5432`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromDir != "" {
				if len(pkgs) > 0 {
					return fmt.Errorf("volume seed: --from-dir and --pkg are two sources: give one")
				}
				files, err := dirSeedFiles("--from-dir", fromDir)
				if err != nil {
					return fmt.Errorf("volume seed: %w", err)
				}
				return seedVolumeFromDir(cmd, endpoint, verbose, args[0], fromDir, files, cmd.OutOrStdout())
			}
			if len(pkgs) == 0 {
				return fmt.Errorf("volume seed: at least one --pkg (or --from-dir) is required")
			}
			return seedVolumeFromPkgs(cmd, endpoint, verbose, args[0], pkgs, pkgSource, src)
		},
	}
	cmd.Flags().StringArrayVar(&pkgs, "pkg", nil, "package providing the seed files (repeatable)")
	cmd.Flags().StringVar(&pkgSource, "pkg-source", "ops", "package source: \"ops\" (default) or \"jerboa\"")
	cmd.Flags().StringVar(&src, "src", "/", "in-package subtree whose contents become the volume root (e.g. /db)")
	cmd.Flags().StringVar(&fromDir, "from-dir", "", "seed from this directory on this machine instead of a package: its contents become the volume root")
	return cmd
}

// seedVolumeFromPkgs resolves pkgs, narrows them to the src subtree, and writes
// the result into the named volume via the daemon's mkfs. Shared by
// `volume seed` and `volume create --seed-pkg`.
func seedVolumeFromPkgs(cmd *cobra.Command, endpoint *string, verbose *bool, name string, pkgs []string, pkgSource, src string) error {
	if err := builder.ValidatePkgSource(pkgSource); err != nil {
		return fmt.Errorf("volume seed: %w", err)
	}
	warnMangledImagePath(cmd.ErrOrStderr(), "--src", src)
	what := strings.Join(pkgs, ", ")
	return seedVolume(cmd, endpoint, verbose, name, what, cmd.OutOrStdout(), func(sp *Spinner) ([]pkg.File, error) {
		sp.Start("Resolving packages")
		var files []pkg.File
		var err error
		if pkgSource == "ops" {
			files, err = resolveOpsPackages(cmd.Context(), pkgs)
		} else {
			files, err = resolvePackages(cmd.Context(), pkgs)
		}
		if err != nil {
			sp.Fail("Package resolution failed")
			return nil, err
		}
		sp.Done(fmt.Sprintf("Resolved %s", what))
		return remapSeedFiles(files, src)
	})
}

// seedVolumeFromDir writes files, the tree under dir as dirSeedFiles listed
// it, into the named volume, dir's contents at the volume root:
// configuration, routes or a site, which a volume mounted where the program
// reads them then provides without building the image again. Shared by
// `volume seed` and `volume create --from-dir`, which list the directory
// before they reach the daemon, so a bad directory changes nothing.
func seedVolumeFromDir(cmd *cobra.Command, endpoint *string, verbose *bool, name, dir string, files []pkg.File, report io.Writer) error {
	return seedVolume(cmd, endpoint, verbose, name, dir, report, func(*Spinner) ([]pkg.File, error) {
		return files, nil
	})
}

// seedVolume checks that the volume exists, gets the files with resolve and
// streams them to the daemon, which makes the volume's file system of them.
// The line saying what was seeded goes to report.
func seedVolume(cmd *cobra.Command, endpoint *string, verbose *bool, name, what string, report io.Writer, resolve func(*Spinner) ([]pkg.File, error)) error {
	sp := newSpinner(cmd.ErrOrStderr(), *verbose)

	client, err := api.Dial(*endpoint)
	if err != nil {
		return fmt.Errorf("volume seed: %w", err)
	}
	defer func() { _ = client.Close() }()
	vol, err := client.VolumeGet(cmd.Context(), name)
	if err != nil {
		return fmt.Errorf("volume seed: volume %q not found (create it with 'jerboa volume create %s'): %w", name, name, err)
	}

	seedFiles, err := resolve(sp)
	if err != nil {
		return fmt.Errorf("volume seed: %w", err)
	}

	label := vol.Label
	if label == "" {
		label = volume.SanitizeLabel(vol.ID)
	}

	sp.Start("Seeding volume on daemon")

	pr := seedContextReader(seedFiles)
	defer func() { _ = pr.Close() }()
	res, err := client.VolumeSeed(cmd.Context(), api.VolumeSeedParams{
		VolumeName: name,
		DiskPath:   vol.DiskPath,
		Label:      label,
		SizeBytes:  vol.SizeBytes,
	}, pr)
	if err != nil {
		sp.Fail("Volume seeding failed")
		return fmt.Errorf("volume seed: %w", err)
	}
	sp.Done(fmt.Sprintf("Seeded %s  ·  %s", name, formatSize(res.SizeBytes)))

	fmt.Fprintf(report, "%s seeded from %s (%s)\n", name, what, formatSize(res.SizeBytes))
	return nil
}

// dirSeedFiles lists the tree under dir as files for a volume, with paths
// relative to dir (errors start with what: the flag or form that named it): regular files and directories, empty ones included. A
// symbolic link or a special file is refused rather than followed: what is
// written to the volume is what the directory holds, nothing outside it.
func dirSeedFiles(what, dir string) ([]pkg.File, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	// The directory named may itself be reached through a link (/tmp on
	// macOS, a link to a project's data): the walk does not enter a link at
	// its root, so it walks the directory the link names. Links inside it
	// are still refused.
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s: %s is not a directory", what, dir)
	}
	var files []pkg.File
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return fmt.Errorf("%s %s: %w", what, p, err)
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			files = append(files, pkg.File{GuestPath: rel, IsDir: true})
		case d.Type().IsRegular():
			// Walked makes the stream open the file without following a
			// link and check it is still this one: a file swapped for a
			// link to a secret after this walk is refused, not copied.
			info, err := d.Info()
			if err != nil {
				return fmt.Errorf("%s %s: %w", what, p, err)
			}
			files = append(files, pkg.File{HostPath: p, GuestPath: rel, Walked: info})
		default:
			return fmt.Errorf("%s is not a regular file or a directory (links are not followed)", rel)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s: %s is empty", what, dir)
	}
	return files, nil
}

// remapSeedFiles narrows resolved package files to those under src and rebases
// their guest paths so src's contents sit at the volume root. src "/" keeps the
// whole tree. The volume is mounted onto a guest directory at run time, so the
// seeded files must be rooted there (e.g. /db's children become the volume root,
// and mounting at /db restores them).
func remapSeedFiles(files []pkg.File, src string) ([]pkg.File, error) {
	want := strings.Trim(filepath.ToSlash(src), "/")
	out := make([]pkg.File, 0, len(files))
	for _, f := range files {
		gp := strings.TrimPrefix(filepath.ToSlash(f.GuestPath), "/")
		var rel string
		switch {
		case want == "":
			rel = gp
		case gp == want:
			continue // the subtree root dir itself; its children carry the data
		case strings.HasPrefix(gp, want+"/"):
			rel = strings.TrimPrefix(gp, want+"/")
		default:
			continue
		}
		if rel == "" {
			continue
		}
		out = append(out, pkg.File{HostPath: f.HostPath, GuestPath: rel, IsDir: f.IsDir})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no files found under --src %q in the resolved packages", src)
	}
	return out, nil
}

func newVolumeCreateCmd(endpoint *string, verbose *bool) *cobra.Command {
	var (
		size      string
		seedPkgs  []string
		pkgSource string
		src       string
		fromDir   string
	)
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new named volume (optionally seeded from a package)",
		Long: `Create a new named volume.

With --seed-pkg, the volume is immediately seeded with initialized data from
the package (create + seed in one step). Use --src to pick the in-package
subtree whose contents become the volume root:

  jerboa volume create pgdata --size 1G --seed-pkg postgresql:18.7 --pkg-source jerboa --src /var/lib/postgresql/data

With --from-dir, it is seeded with a directory of this machine instead, for
files a program reads (configuration, routes, a site):

  jerboa volume create site --size 256M --from-dir ./public
  jerboa run jerboa/nginx -v site:/etc/nginx/html:ro -p 8080:80`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if fromDir != "" && len(seedPkgs) > 0 {
				return fmt.Errorf("volume create: --from-dir and --seed-pkg are two sources: give one")
			}
			sizeBytes, err := volume.ParseSize(size)
			if err != nil {
				return fmt.Errorf("volume create: invalid size: %w", err)
			}
			// 0 on the wire asks for the default size: an explicit 0 or a
			// negative size is a mistake, not a request for 1G.
			if sizeBytes <= 0 {
				return fmt.Errorf("volume create: --size must be greater than 0, got %q", size)
			}
			// The directory is checked before the volume is made: a typo
			// must not leave an empty volume that the retry collides with.
			var dirFiles []pkg.File
			if fromDir != "" {
				if dirFiles, err = dirSeedFiles("--from-dir", fromDir); err != nil {
					return fmt.Errorf("volume create: %w", err)
				}
			}
			client, err := api.Dial(*endpoint)
			if err != nil {
				return fmt.Errorf("volume create: %w", err)
			}
			defer func() { _ = client.Close() }()
			v, err := client.VolumeCreate(cmd.Context(), name, sizeBytes)
			if err != nil {
				return fmt.Errorf("volume create: %w", err)
			}
			if len(seedPkgs) > 0 {
				if err := seedVolumeFromPkgs(cmd, endpoint, verbose, name, seedPkgs, pkgSource, src); err != nil {
					return err
				}
			}
			if fromDir != "" {
				if err := seedVolumeFromDir(cmd, endpoint, verbose, name, fromDir, dirFiles, cmd.OutOrStdout()); err != nil {
					return err
				}
			}
			fmt.Fprintln(cmd.OutOrStdout(), v.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&size, "size", "1G", "volume size (e.g. 512M, 1G, 2G)")
	cmd.Flags().StringArrayVar(&seedPkgs, "seed-pkg", nil, "seed the new volume with data from this package (repeatable)")
	cmd.Flags().StringVar(&pkgSource, "pkg-source", "ops", "package source for --seed-pkg: \"ops\" (default) or \"jerboa\"")
	cmd.Flags().StringVar(&src, "src", "/", "in-package subtree whose contents become the volume root (e.g. /db)")
	cmd.Flags().StringVar(&fromDir, "from-dir", "", "seed the new volume from this directory on this machine: its contents become the volume root")
	return cmd
}

func newVolumeLsCmd(endpoint *string, outputFmt *string) *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List volumes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := api.Dial(*endpoint)
			if err != nil {
				return fmt.Errorf("volume ls: %w", err)
			}
			defer func() { _ = client.Close() }()
			vols, err := client.VolumeList(cmd.Context())
			if err != nil {
				return fmt.Errorf("volume ls: %w", err)
			}
			if *outputFmt == "json" {
				views := make([]volumeView, 0, len(vols))
				for _, v := range vols {
					if v != nil {
						views = append(views, viewOfVolume(v))
					}
				}
				return printJSON(cmd.OutOrStdout(), views)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tSIZE\tCREATED")
			for _, v := range vols {
				if v == nil {
					continue
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n",
					v.ID,
					humanBytes(v.SizeBytes),
					v.CreatedAt.Format("2006-01-02 15:04:05"),
				)
			}
			return w.Flush()
		},
	}
}

func newVolumeRmCmd(endpoint *string) *cobra.Command {
	return &cobra.Command{
		Use:     "rm <name>",
		Aliases: []string{"remove"},
		Short:   "Remove a volume",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*endpoint)
			if err != nil {
				return fmt.Errorf("volume rm: %w", err)
			}
			defer func() { _ = client.Close() }()
			if err := client.VolumeRemove(cmd.Context(), args[0], ""); err != nil {
				return fmt.Errorf("volume rm: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		},
	}
}

func newVolumeInspectCmd(endpoint *string) *cobra.Command {
	return &cobra.Command{
		Use:   "inspect <name>",
		Short: "Show detailed information about a volume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := api.Dial(*endpoint)
			if err != nil {
				return fmt.Errorf("volume inspect: %w", err)
			}
			defer func() { _ = client.Close() }()
			v, err := client.VolumeGet(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("volume inspect: %w", err)
			}
			return printJSON(cmd.OutOrStdout(), viewOfVolume(v))
		},
	}
}

// volumeView is what volume ls and inspect print of a volume: the daemon's
// record without the path of its disk file, which is the daemon's own
// business (it may be on another machine) and not something to edit.
type volumeView struct {
	ID        string    `json:"id"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
	Label     string    `json:"label,omitempty"`
	Ephemeral bool      `json:"ephemeral,omitempty"`
}

func viewOfVolume(v *volume.Volume) volumeView {
	return volumeView{ID: v.ID, SizeBytes: v.SizeBytes, CreatedAt: v.CreatedAt, Label: v.Label, Ephemeral: v.Ephemeral}
}

func humanBytes(b int64) string {
	const (
		KB = 1 << 10
		MB = 1 << 20
		GB = 1 << 30
	)
	switch {
	case b >= GB:
		return fmt.Sprintf("%.1fG", float64(b)/GB)
	case b >= MB:
		return fmt.Sprintf("%.1fM", float64(b)/MB)
	case b >= KB:
		return fmt.Sprintf("%.1fK", float64(b)/KB)
	default:
		return fmt.Sprintf("%dB", b)
	}
}
