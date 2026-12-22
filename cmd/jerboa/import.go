package main

import (
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/builder"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/naming"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/sbom"
)

func newImportCmd(endpoint *string, verbose *bool) *cobra.Command {
	var (
		nameFlag        string
		tagFlag         string
		filePath        string
		argsFlag        []string
		envFlags        []string
		importSecretEnv bool
		libs            []string
		platform        string
		memory          string
		cpus            int
		ports           []string
		cwd             string
		user            string
		fork            int
		diskSize        string
		sbomOut         string
	)
	cmd := &cobra.Command{
		Use:   "import <docker-image>",
		Short: "Import a Docker image directly as a Jerboa unikernel image",
		Long: `Extract the program binary and its shared library closure from a Docker
image and build a runnable Jerboa unikernel image directly in the daemon's
image store.

Without --file, the program is derived from the Docker image's Entrypoint/Cmd
and resolved on the container's PATH. Images whose entrypoint is a shell
script (such as docker-entrypoint.sh) require --file pointing to the real
ELF binary.

Docker ENV and WORKDIR entries are imported into the Jerboa image (override
with --env / --cwd). Docker ENV keys whose names look like secrets (such as
*_PASSWORD, *_SECRET, *_TOKEN, *_API_KEY) are skipped by default so credentials
are not baked into pushable images; pass --import-secret-env to include them
or pass secrets at run time with jerboa run -e. Docker USER names are not
mapped automatically; pass --user UID:GID explicitly when the service should
run non-root.

Examples:
  jerboa import redis:7.4 --name redis --file /usr/local/bin/redis-server
  jerboa import nginx:1.27 --name nginx --file /usr/sbin/nginx --arg -g --arg "daemon off;"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			if strings.TrimSpace(nameFlag) == "" {
				return fmt.Errorf("import: --name is required (e.g. --name myimage or --name myimage:v1)")
			}
			imgName, imgTag := splitImageNameTag(nameFlag, tagFlag, cmd.Flags().Changed("tag"))
			if err := naming.ValidateNewImageName(imgName, imgTag); err != nil {
				return fmt.Errorf("import: %w", err)
			}
			if err := pkg.ValidatePlatform(platform); err != nil {
				return fmt.Errorf("import: %w", err)
			}
			if err := image.ValidateRunConfig(image.Config{Memory: memory, CPUs: cpus}); err != nil {
				return fmt.Errorf("import: %w", err)
			}
			proc := image.Process{User: user, Cwd: cwd, Fork: fork}
			if err := proc.Validate(); err != nil {
				return fmt.Errorf("import: %w", err)
			}
			if diskSize != "" {
				if _, err := image.ParseDiskSize(diskSize); err != nil {
					return fmt.Errorf("import: %w", err)
				}
			}
			extraEnv, err := parseEnvPairs(envFlags)
			if err != nil {
				return fmt.Errorf("import: %w", err)
			}
			for _, p := range ports {
				parts := strings.SplitN(p, ":", 2)
				if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
					return fmt.Errorf("import: invalid --publish %q: expected host:guest", p)
				}
			}

			warnMangledImagePath(cmd.ErrOrStderr(), "--file", filePath)
			sp := newSpinner(cmd.ErrOrStderr(), *verbose)

			sp.Start("Inspecting Docker image " + args[0])
			origin, err := pkg.PinDocker(cmd.Context(), args[0], platform)
			if err != nil {
				sp.Fail("Docker inspect failed")
				return fmt.Errorf("import: %w", err)
			}
			dockerImage := origin.ImageID
			dockerCfg, cfgErr := pkg.InspectDockerImage(dockerImage)
			sp.Done("Resolved " + termField(args[0]))
			if cfgErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not read Docker image config (ENV, WORKDIR and default args skipped): %v\n", cfgErr)
			}

			derivedArgs := []string(nil)
			if filePath == "" {
				resolved, err := deriveDockerProgram(cmd, dockerImage)
				if err != nil {
					return fmt.Errorf("import: %w", err)
				}
				filePath = resolved
				if cfgErr == nil {
					derivedArgs = dockerCfg.ProgramArgs()
				}
			}

			finalArgs, finalEnv, importedEnvKeys, skippedSecretKeys, finalCwd := mergeImportConfig(
				dockerCfg, cfgErr == nil, derivedArgs, argsFlag, cmd.Flags().Changed("arg"), extraEnv, cwd, importSecretEnv,
			)
			cwd = finalCwd
			proc.Cwd = cwd
			if len(importedEnvKeys) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: imported Docker ENV keys (%s); override with --env if needed\n", strings.Join(importedEnvKeys, ", "))
			}
			if len(skippedSecretKeys) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: skipped secret-looking Docker ENV keys (%s) so credentials are not baked into the image; pass --import-secret-env to keep them or pass them at run time with 'jerboa run -e'\n", strings.Join(skippedSecretKeys, ", "))
			}

			sp.Start(fmt.Sprintf("Extracting %s and libraries from %s", termField(filePath), termField(args[0])))
			files, cleanup, err := pkg.FromDocker(dockerImage, filePath, libs, platform)
			if err != nil {
				sp.Fail("Docker extraction failed")
				return fmt.Errorf("import: %w", err)
			}
			defer cleanup()
			if len(files) == 0 {
				sp.Fail("Docker extraction failed")
				return fmt.Errorf("import: no files extracted from %s", args[0])
			}
			sp.Done(fmt.Sprintf("Extracted %d files", len(files)))

			programHost, programGuest, err := findProgramBinary(files, filePath)
			if err != nil {
				return fmt.Errorf("import: %w", err)
			}
			if _, err := pkg.ValidateImage(programHost, programGuest, files, platform); err != nil {
				return fmt.Errorf("import: %w", err)
			}

			refs := []pkg.Reference{{
				Source:     "docker",
				Name:       args[0],
				Version:    origin.ImageID,
				Platform:   platform,
				SHA256:     strings.TrimPrefix(origin.ImageID, "sha256:"),
				Provenance: origin,
			}}
			bom, err := sbom.Generate(sbom.Input{
				Platform:    platform,
				Program:     programHost,
				ProgramPath: programGuest,
				Files:       files,
				Packages:    refs,
				Tool:        version,
				Created:     sourceDateEpoch(),
			})
			if err != nil {
				return fmt.Errorf("import: %w", err)
			}
			if sbomOut != "" {
				if err := writeSBOM(sbomOut, bom); err != nil {
					return fmt.Errorf("import: %w", err)
				}
			}
			if err := sbom.Check(bom); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the image's SBOM is not stored with it: %v\n", err)
				bom = nil
			}

			sp.Start("Assembling image on daemon")
			client, err := api.Dial(*endpoint)
			if err != nil {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("import: connect to daemon: %w", err)
			}
			defer func() { _ = client.Close() }()
			if err := requireBuildProcess(cmd.Context(), client, builder.ProgramConfig{
				User: proc.User,
				Cwd:  proc.Cwd,
				Fork: proc.Fork,
			}); err != nil {
				sp.Fail("Image assembly failed")
				return err
			}

			pr := buildContextReader(pkg.File{HostPath: programHost}, programGuest, files)
			defer func() { _ = pr.Close() }()
			res, err := client.ImageBuild(cmd.Context(), api.BuildParams{
				Name:        imgName,
				Tag:         imgTag,
				Platform:    platform,
				Program:     buildProgramPath,
				ProgramPath: programGuest,
				Memory:      memory,
				CPUs:        cpus,
				Args:        finalArgs,
				Env:         finalEnv,
				User:        proc.User,
				Cwd:         proc.Cwd,
				Fork:        proc.Fork,
				Ports:       ports,
				DiskSize:    diskSize,
				Kernel:      image.KernelJerboa,
				Created:     sourceDateEpoch(),
				SBOM:        bom,
			}, pr)
			if err != nil {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("import: %w", err)
			}

			elapsed := time.Since(start)
			sizeStr := imageSize(res)
			sp.Done(fmt.Sprintf("%s:%s  ·  %s  ·  imported in %s", res.Name, res.Tag, sizeStr, formatDuration(elapsed)))
			for _, w := range res.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s  %s:%s  ·  %s  ·  imported in %s\n",
				res.DiskDigest, res.Name, res.Tag, sizeStr, formatDuration(elapsed))
			return nil
		},
	}

	cmd.Flags().StringVar(&nameFlag, "name", "", "Jerboa image name (name or name:tag, required)")
	cmd.Flags().StringVar(&tagFlag, "tag", "latest", "image tag (overrides tag in --name when set)")
	cmd.Flags().StringVar(&filePath, "file", "", "path to the ELF binary inside the Docker image (default: derived from Entrypoint/Cmd)")
	cmd.Flags().StringArrayVar(&argsFlag, "arg", nil, "program argument (repeatable; overrides Docker Cmd args)")
	cmd.Flags().StringArrayVarP(&envFlags, "env", "e", nil, "environment variable KEY=VALUE (repeatable; overrides Docker ENV)")
	cmd.Flags().BoolVar(&importSecretEnv, "import-secret-env", false, "also import Docker ENV keys whose names look like secrets (skipped by default)")
	cmd.Flags().StringArrayVar(&libs, "libs", nil, "additional library paths inside the container to include (repeatable)")
	cmd.Flags().StringVar(&platform, "platform", "linux/"+pkg.ArchSlug(), "target platform (e.g. linux/amd64, linux/arm64)")
	cmd.Flags().StringVar(&memory, "memory", "256M", "default VM memory")
	cmd.Flags().IntVar(&cpus, "cpus", 1, "default VM CPU count")
	cmd.Flags().StringArrayVarP(&ports, "publish", "p", nil, "default port mapping host:guest (repeatable)")
	cmd.Flags().StringVar(&cwd, "cwd", "", "working directory inside the guest (default: Docker WORKDIR or /)")
	cmd.Flags().StringVar(&user, "user", "", "numeric UID:GID to run as (default: 0:0)")
	cmd.Flags().IntVar(&fork, "fork", 0, "maximum concurrent processes via fork (0 for none, 2..65536)")
	cmd.Flags().StringVar(&diskSize, "disk-size", "", "minimum boot disk size (e.g. 512M, 1G)")
	cmd.Flags().StringVar(&sbomOut, "sbom", "", "also write the image's CycloneDX SBOM to this file")
	return cmd
}

func mergeImportConfig(
	dockerCfg *pkg.DockerImageConfig,
	hasDockerCfg bool,
	derivedArgs []string,
	argsFlag []string,
	argsChanged bool,
	extraEnv map[string]string,
	cwd string,
	includeSecretEnv bool,
) ([]string, map[string]string, []string, []string, string) {
	finalArgs := argsFlag
	if !argsChanged && len(derivedArgs) > 0 {
		finalArgs = derivedArgs
	}
	finalEnv := make(map[string]string)
	var importedKeys []string
	var skippedSecretKeys []string
	if hasDockerCfg && dockerCfg != nil {
		for _, pair := range dockerCfg.Env {
			k, v, ok := strings.Cut(pair, "=")
			if !ok || k == "" || strings.ContainsAny(k, "\x00=\n\r") || strings.ContainsRune(v, 0) {
				continue
			}
			if !includeSecretEnv && isSecretLookingEnvKey(k) {
				if _, explicit := extraEnv[k]; !explicit {
					skippedSecretKeys = append(skippedSecretKeys, k)
					continue
				}
			}
			finalEnv[k] = v
			importedKeys = append(importedKeys, k)
		}
		sort.Strings(importedKeys)
		sort.Strings(skippedSecretKeys)
		if cwd == "" && dockerCfg.WorkingDir != "" && strings.HasPrefix(dockerCfg.WorkingDir, "/") && path.Clean(dockerCfg.WorkingDir) == dockerCfg.WorkingDir {
			cwd = dockerCfg.WorkingDir
		}
	}
	for k, v := range extraEnv {
		finalEnv[k] = v
	}
	return finalArgs, finalEnv, importedKeys, skippedSecretKeys, cwd
}

func isSecretLookingEnvKey(k string) bool {
	upper := strings.ToUpper(k)
	for _, pat := range []string{"PASSWORD", "PASSWD", "SECRET", "TOKEN", "API_KEY", "APIKEY", "PRIVATE_KEY", "CREDENTIAL", "AUTH"} {
		if strings.Contains(upper, pat) {
			return true
		}
	}
	return false
}

func splitImageNameTag(nameFlag, tagFlag string, tagExplicit bool) (string, string) {
	raw := strings.TrimSpace(nameFlag)
	name := raw
	tag := tagFlag
	lastSlash := strings.LastIndex(raw, "/")
	if colon := strings.LastIndex(raw, ":"); colon > lastSlash {
		name = raw[:colon]
		if !tagExplicit {
			tag = raw[colon+1:]
		}
	}
	if tag == "" {
		tag = "latest"
	}
	return name, tag
}

func parseEnvPairs(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" || strings.ContainsRune(k, 0) || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("invalid --env %q: expected KEY=VALUE", p)
		}
		out[k] = v
	}
	return out, nil
}

// deriveDockerProgram inspects dockerImage, rejects shell launchers (a
// unikernel cannot run them), and resolves bare names on the container's PATH.
func deriveDockerProgram(cmd *cobra.Command, dockerImage string) (string, error) {
	cfg, err := pkg.InspectDockerImage(dockerImage)
	if err != nil {
		return "", err
	}
	candidate := cfg.ProgramCandidate()
	if candidate == "" {
		return "", fmt.Errorf("image %s declares no Entrypoint or Cmd; pass --file with the binary to extract", dockerImage)
	}
	if pkg.IsShellLauncher(candidate) {
		return "", fmt.Errorf(
			"image %s starts through a shell launcher (%s), which cannot run in a single-process unikernel;\n"+
				"pass --file with the real binary the script launches (e.g. --file /usr/local/bin/redis-server)",
			dockerImage, candidate)
	}
	resolved, err := pkg.ResolveDockerProgramPath(dockerImage, candidate)
	if err != nil {
		return "", err
	}
	printDerivedProgram(cmd.ErrOrStderr(), resolved, cfg.ProgramArgs())
	return resolved, nil
}

// printDerivedProgram reports the program read from the image config.
func printDerivedProgram(w io.Writer, resolved string, args []string) {
	fmt.Fprintf(w, "Derived program from image config: %s", termField(resolved))
	if len(args) > 0 {
		clean := make([]string, len(args))
		for i, a := range args {
			clean[i] = termField(a)
		}
		fmt.Fprintf(w, " (image args: %v — override with --arg)", clean)
	}
	fmt.Fprintln(w)
}
