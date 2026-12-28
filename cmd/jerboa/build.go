package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/builder"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/imageconfig"
	"github.com/AitorConS/jerboa/internal/naming"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/preflight"
	"github.com/AitorConS/jerboa/internal/sbom"
)

// buildProgramPath is the reserved tar path under which the compiled program
// binary is streamed in a build context. The daemon splits it out and places
// it at /program in the image, so it must not collide with real guest paths.
const buildProgramPath = ".jerboa-program"

// absPath resolves p to an absolute path, returning p unchanged on error.
func absPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

func newBuildCmd(endpoint *string, verbose *bool) *cobra.Command {
	var (
		name        string
		tag         string
		fromFlag    string
		verify      bool
		identity    string
		memory      string
		cpus        int
		port        int
		pkgs        []string
		pkgSource   string
		lang        string
		pkgManager  string
		platform    string
		entrypoint  string
		configFile  string
		noPreflight bool
		smoke       bool
		sizeReportF string
		sbomOut     string
		allow       buildAllow
	)
	cmd := &cobra.Command{
		Use:   "build <path>",
		Short: "Build a unikernel image from a binary or source directory",
		Long: `Build a unikernel image from a static ELF binary or a source directory.

If <path> is a file, it is used directly as the binary (legacy mode).
If <path> is a directory and --lang is specified, the appropriate language
driver compiles the project first, then packages the result.
If --lang is omitted for a directory, the language is auto-detected from
project markers (go.mod, package.json, etc.).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("pkg") || cmd.Flags().Changed("pkg-source") {
				return fmt.Errorf("build: --pkg and --pkg-source were removed in 0.1.0; use from in unikernel.toml or --from on the command line (or lang = \"raw\" with [[copy]] for custom runtimes)")
			}
			// A name or tag the store refuses stops the build before it
			// compiles anything.
			if name != "" || cmd.Flags().Changed("tag") {
				checkName := name
				if checkName == "" {
					checkName = "image"
				}
				if err := naming.ValidateNewImageName(checkName, tag); err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}
			buildStart := time.Now()
			sp := newSpinner(cmd.ErrOrStderr(), *verbose)

			// Flags that need nothing built are refused before anything is.
			if sizeReportF != "" && sizeReportF != "text" && sizeReportF != "json" {
				return fmt.Errorf("build: --size-report must be text or json, not %q", sizeReportF)
			}
			if lang != "" {
				if _, err := builder.ParseLang(lang); err != nil {
					return fmt.Errorf("build: --lang: %w", err)
				}
			}
			if pkgManager != "" {
				if _, err := builder.ParseNodePackageManager(pkgManager); err != nil {
					return fmt.Errorf("build: --package-manager: %w", err)
				}
			}
			if cmd.Flags().Changed("port") && (port < 1 || port > 65535) {
				return fmt.Errorf("build: --port must be between 1 and 65535, got %d", port)
			}

			srcPath := absPath(args[0])

			var binaryPath string
			var programPath string
			var programArgs []string
			var cfg *builder.Config
			info, err := os.Stat(srcPath)
			if err != nil {
				return fmt.Errorf("build: stat %s: %w", srcPath, err)
			}

			// Package architecture must follow the requested guest, including
			// binary builds, rather than the architecture of this CLI process.
			packageArch := pkg.ArchSlug()
			if platform != "" {
				if err := pkg.ValidatePlatform(platform); err != nil {
					return err
				}
				target, err := builder.ParsePlatform(platform)
				if err != nil {
					return err
				}
				packageArch = target.Arch
			} else if !info.IsDir() {
				if f, err := elf.Open(srcPath); err == nil {
					switch f.Machine {
					case elf.EM_X86_64:
						packageArch = "amd64"
					case elf.EM_AARCH64:
						packageArch = "arm64"
					}
					f.Close()
				}
			}
			platform = "linux/" + packageArch
			cmd.SetContext(context.WithValue(cmd.Context(), packagePlatformKey{}, packageArch))

			// Writers for build output: info messages and subprocess output.
			infoW := io.Writer(io.Discard)
			if *verbose {
				infoW = cmd.ErrOrStderr()
			}
			subW := sp.SubWriter()

			if configFile != "" && !info.IsDir() {
				return fmt.Errorf("build: -f/--file only applies when building from a source directory")
			}

			// Load unikernel.toml first: it can declare packages ([build] pkgs)
			// and the package source, so the build is reproducible without flags.
			if info.IsDir() {
				if configFile != "" {
					cfg, err = builder.LoadConfigFile(absPath(configFile))
				} else {
					cfg, err = builder.LoadConfig(srcPath)
				}
				if err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}

			// The confinement of the build steps, decided before anything
			// runs and reported on every build, not only with --verbose.
			var sandbox builder.Sandbox
			if info.IsDir() {
				sandbox, err = buildSandbox(cfg, *endpoint, buildPolicyFiles(srcPath, configFile), allow)
				if err != nil {
					return err
				}
				// Every step of the build writes to the project directory
				// it started with.
				sandbox, err = sandbox.PinProject(srcPath)
				if err != nil {
					return fmt.Errorf("build: %w", err)
				}
				fmt.Fprintln(cmd.ErrOrStderr(), describeBuildSandbox(cfg, sandbox))
			}

			// Effective base image: explicit --from flag > top-level `from` in unikernel.toml >
			// default official base image for Node/Python when building a directory.
			fromRef := fromFlag
			if fromRef == "" && cfg != nil {
				fromRef = cfg.From
			}
			if fromRef != "" && !info.IsDir() {
				return fmt.Errorf("build: --from only applies when building from a directory")
			}
			if fromRef == "" && info.IsDir() {
				defLang := builder.LangUnknown
				if cfg != nil && cfg.HasStages() {
					finalStage := cfg.Stages[len(cfg.Stages)-1]
					if l, lerr := builder.ParseLang(finalStage.Lang); lerr == nil {
						defLang = l
					}
				} else {
					var hint builder.Lang
					if lang != "" {
						hint, _ = builder.ParseLang(lang)
					} else if cfg != nil {
						hint = cfg.LangHint()
					}
					if detected, derr := builder.DetectLanguage(srcPath, hint); derr == nil {
						defLang = detected
					}
				}
				if defBase, berr := builder.DefaultBaseImage(defLang, srcPath); berr != nil {
					return fmt.Errorf("build: %w", berr)
				} else if defBase != "" {
					fromRef = defBase
					fmt.Fprintf(infoW, "using default base image for %s: %s\n", defLang, fromRef)
				}
			}

			// The image's run defaults: [run] memory/cpus unless an explicit
			// flag overrides them, checked before anything is resolved or built: the daemon
			// refuses to run an image whose defaults it would not accept.
			// When building on top of a base image (from), unset memory/cpus are
			// sent empty/0 so the daemon inherits the base image's defaults.
			runMemory, runCPUs := memory, cpus
			if fromRef != "" {
				if !cmd.Flags().Changed("memory") {
					runMemory = ""
				}
				if !cmd.Flags().Changed("cpus") {
					runCPUs = 0
				}
			}
			if info.IsDir() && cfg != nil {
				if !cmd.Flags().Changed("memory") && cfg.Run.Memory != "" {
					runMemory = cfg.Run.Memory
				}
				if !cmd.Flags().Changed("cpus") && cfg.Run.CPUs != 0 {
					runCPUs = cfg.Run.CPUs
				}
			}
			if err := image.ValidateRunConfig(image.Config{Memory: runMemory, CPUs: runCPUs}); err != nil {
				return fmt.Errorf("build: %w (set by --memory, --cpus or [run] in %s)", err, builder.ConfigFileName)
			}
			// They are baked into the image manifest and inherited at run time
			// (see jerboa run).
			memory, cpus = runMemory, runCPUs

			var baseInfo api.ImageManifestResult
			if fromRef != "" {
				sp.Start("Resolving base image " + fromRef)
				baseInfo, err = resolveBaseImage(cmd, *endpoint, fromRef, platform, verify, identity)
				if err != nil {
					sp.Fail("Base image resolution failed")
					return fmt.Errorf("build: %w", err)
				}
				sp.Done(fmt.Sprintf("Base image %s (%s)", fromRef, shortDigest(baseInfo.DiskDigest)))
			}

			var pkgFiles []pkg.File
			pkgEnv := make(map[string]string)

			// builtBinary is set when binaryPath is a build output, written
			// where the build steps could replace it.
			var builtBinary bool
			if info.IsDir() {
				// The policy files as they were before any build step ran: a
				// step must not change them, nor create one bubblewrap could
				// not bind read-only because it did not exist yet.
				policy := snapshotBuildPolicy(sandbox, sandbox.ReadOnly)
				if cfg != nil && cfg.HasStages() {
					sp.Start("Building project")
					var cleanupBinary bool
					var cleanupKept func()
					var stageEntrypoint string
					var stageEnv map[string]string
					binaryPath, programPath, stageEntrypoint, stageEnv, pkgFiles, cleanupBinary, cleanupKept, err = buildStages(cmd, cfg, sandbox, srcPath, pkgFiles, platform, fromRef, pkgManager, infoW, subW)
					if cleanupKept != nil {
						defer cleanupKept()
					}
					builtBinary = cleanupBinary
					if cleanupBinary && binaryPath != "" {
						defer func() { _ = os.Remove(binaryPath) }()
					}
					if perr := policy.check(); perr != nil {
						sp.Fail("Build failed")
						return perr
					}
					if err != nil {
						sp.Fail("Build failed")
						return err
					}
					sp.Done("Build complete")
					if stageEntrypoint != "" {
						entrypoint = stageEntrypoint
					}
					for k, v := range stageEnv {
						pkgEnv[k] = v
					}
				} else {
					sp.Start("Building project")
					var buildEntrypoint string
					var driverEnv map[string]string
					var cleanupBinary bool
					binaryPath, programPath, buildEntrypoint, programArgs, driverEnv, cleanupBinary, err = buildSingle(cmd, srcPath, cfg, sandbox, lang, pkgManager, platform, fromRef, &pkgFiles, infoW, subW)
					builtBinary = cleanupBinary
					if cleanupBinary && binaryPath != "" {
						defer func() { _ = os.Remove(binaryPath) }()
					}
					if perr := policy.check(); perr != nil {
						sp.Fail("Build failed")
						return perr
					}
					if err != nil {
						sp.Fail("Build failed")
						return err
					}
					sp.Done("Build complete")
					if buildEntrypoint != "" {
						entrypoint = buildEntrypoint
					}
					// Driver env (e.g. PYTHONPATH) overrides package manifest env for same keys.
					for k, v := range driverEnv {
						pkgEnv[k] = v
					}
				}
			} else {
				binaryPath = srcPath
			}

			if name == "" {
				// The name taken from the path is lowercased, as an image
				// name must be: ./MyServer builds myserver.
				name = strings.ToLower(filepath.Base(filepath.Clean(args[0])))
			}
			if err := naming.ValidateNewImageName(name, tag); err != nil {
				return fmt.Errorf("build: %w (set the image's name with --name)", err)
			}

			var diskSize string
			var runPorts []string
			portsOverride := false
			templates := cfg.ImageSpec()
			var programCfg builder.ProgramConfig
			if cfg != nil {
				programCfg = cfg.Program
				diskSize = cfg.Build.DiskSize
				// Bake declared directories (e.g. volume mount points) into the
				// image as empty dirs. A volume can only be mounted onto a
				// directory that already exists in the root image.
				for _, d := range cfg.Build.Dirs {
					guest := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+d)), "/")
					pkgFiles = append(pkgFiles, pkg.File{GuestPath: guest, IsDir: true})
				}

				// [env] table: user-declared environment, highest priority so it
				// overrides package/driver env for the same keys.
				for k, v := range cfg.Env {
					pkgEnv[k] = v
				}

				// [run] ports: default publish maps recorded in the manifest.
				runPorts = cfg.Run.Ports
				portsOverride = cfg.PortsDefined
			}
			// CLI --port overrides [run] ports from unikernel.toml and any
			// inherited base-image ports, matching --memory and --cpus.
			if cmd.Flags().Changed("port") {
				runPorts = []string{fmt.Sprintf("%d:%d", port, port)}
				portsOverride = true
			}

			// Build-context precedence: the project's own files shadow package
			// files at the same guest path. Resolve it here, before anything
			// looks at the list, so validation, preflight and the uploaded tar
			// all see exactly what lands in the image. Provenance is read first:
			// a package whose files end up fully shadowed still took part in the
			// build and stays recorded in the manifest.
			pkgRefs := packageReferences(pkgFiles)
			pkgFiles = pkg.ApplyContextPrecedence(pkgFiles)

			// Preflight: catch at build time what would otherwise be a cryptic
			// boot failure inside the guest (dynamic binary without its loader,
			// missing shared libraries, absent entrypoint script...). When
			// building on top of a base image, the daemon validates the merged
			// base + overlay ELF closure directly.
			if fromRef == "" {
				if _, err := pkg.ValidateImage(binaryPath, programPath, pkgFiles, "linux/"+packageArchFor(cmd.Context())); err != nil {
					return fmt.Errorf("build: %w", err)
				}
				if !noPreflight {
					findings := preflight.CheckImagePlatform(binaryPath, pkgFiles, entrypoint, programPath, "linux/"+packageArchFor(cmd.Context()))
					if len(findings) > 0 {
						fmt.Fprintf(cmd.ErrOrStderr(), "Preflight found problems with the image contents:\n%s", preflight.Format(findings))
					}
					if preflight.HasErrors(findings) {
						return fmt.Errorf("build: preflight failed (the image would not boot); fix the findings above or rerun with --no-preflight to skip the check")
					}
				}
			}

			if sizeReportF != "" && binaryPath != "" {
				report, err := buildSizeReport(binaryPath, programPath, pkgFiles)
				if err != nil {
					return fmt.Errorf("build: %w", err)
				}
				// JSON goes to stdout for tooling; the table is a diagnostic.
				out := cmd.ErrOrStderr()
				if sizeReportF == "json" {
					out = cmd.OutOrStdout()
				}
				if err := writeSizeReport(out, report, sizeReportF); err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}

			sourceDir := ""
			if info.IsDir() {
				sourceDir = srcPath
			}
			var sbomBase *sbom.BaseImage
			sbomProgramPath := programPath
			if fromRef != "" {
				sbomBase = &sbom.BaseImage{Ref: fromRef, DiskDigest: baseInfo.DiskDigest}
				if sbomProgramPath == "" && binaryPath == "" {
					sbomProgramPath = baseInfo.Program
				}
			}
			var sbomProgramName, sbomProgramVersion string
			if cfg != nil {
				sbomProgramName = cfg.Program.Name
				sbomProgramVersion = cfg.Program.Version
			}
			bom, err := sbom.Generate(sbom.Input{
				Platform:       "linux/" + packageArchFor(cmd.Context()),
				Program:        binaryPath,
				ProgramPath:    sbomProgramPath,
				ProgramName:    sbomProgramName,
				ProgramVersion: sbomProgramVersion,
				Base:           sbomBase,
				Files:          pkgFiles,
				Packages:       pkgRefs,
				SourceDir:      sourceDir,
				Tool:           version,
				Created:        sourceDateEpoch(),
			})
			if err != nil {
				return fmt.Errorf("build: %w", err)
			}
			if sbomOut != "" {
				if err := writeSBOM(sbomOut, bom); err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}
			if err := sbom.Check(bom); err != nil {
				// Too large to keep with the image; the build goes on without it.
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the image's SBOM is not stored with it: %v\n", err)
				bom = nil
			}

			sp.Start("Assembling image on daemon")
			client, err := api.Dial(*endpoint)
			if err != nil {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("build: connect to daemon: %w", err)
			}
			defer func() { _ = client.Close() }()
			if err := requireBuildProcess(cmd.Context(), client, programCfg); err != nil {
				sp.Fail("Image assembly failed")
				return err
			}
			if err := requireTemplates(cmd.Context(), client, templates); err != nil {
				sp.Fail("Image assembly failed")
				return err
			}

			var program pkg.File
			contextProgram := ""
			if binaryPath != "" {
				program = pkg.File{HostPath: binaryPath}
				contextProgram = buildProgramPath
				if builtBinary {
					// What the build produced, as it is now: the context streams
					// it only if it is still this file.
					walked, err := os.Lstat(binaryPath)
					if err != nil {
						sp.Fail("Image assembly failed")
						return fmt.Errorf("build: %w", err)
					}
					if !walked.Mode().IsRegular() {
						sp.Fail("Image assembly failed")
						return fmt.Errorf("build: the build output %s is not a regular file: did a build step replace it?", binaryPath)
					}
					program.Walked = walked
				}
			}
			pr := buildContextReader(program, programPath, pkgFiles)
			defer func() { _ = pr.Close() }()
			res, err := client.ImageBuild(cmd.Context(), api.BuildParams{
				Name:          name,
				Platform:      "linux/" + packageArchFor(cmd.Context()),
				Packages:      pkgRefs,
				Tag:           tag,
				BaseImage:     baseInfo.DiskDigest,
				BaseRef:       fromRef,
				Program:       contextProgram,
				ProgramPath:   programPath,
				Memory:        memory,
				CPUs:          cpus,
				Entrypoint:    entrypoint,
				Args:          programArgs,
				ArgsOverride:  cfg != nil && cfg.ArgsDefined,
				Env:           pkgEnv,
				User:          programCfg.User,
				Cwd:           programCfg.Cwd,
				Fork:          programCfg.Fork,
				ForkOverride:  cfg != nil && cfg.ForkDefined,
				Templates:     templates,
				Port:          port,
				Ports:         runPorts,
				PortsOverride: portsOverride,
				DiskSize:      diskSize,
				Kernel:        image.KernelJerboa,
				Created:       sourceDateEpoch(),
				SBOM:          bom,
			}, pr)
			if err != nil {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("build: %w", err)
			}

			if res.Kernel != image.KernelJerboa {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("build: the daemon built %s:%s for the C kernel: it predates the jerboa kernel; update jerboad and build again", res.Name, res.Tag)
			}

			elapsed := time.Since(buildStart)
			sizeStr := imageSize(res)
			sp.Done(fmt.Sprintf("%s:%s  ·  %s  ·  built in %s", res.Name, res.Tag, sizeStr, formatDuration(elapsed)))
			for _, w := range res.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
			}

			// With --size-report=json, stdout carries only the JSON report.
			summaryOut := cmd.OutOrStdout()
			if sizeReportF == "json" {
				summaryOut = cmd.ErrOrStderr()
			}
			fmt.Fprintf(summaryOut, "%s  %s:%s  ·  %s  ·  built in %s\n",
				res.DiskDigest, res.Name, res.Tag, sizeStr, formatDuration(elapsed))

			// --smoke: boot the image once against the daemon to prove it starts,
			// then tear the test VM down. Catches what static preflight cannot
			// (runtime config errors, fork/exec attempts, OOM at startup).
			if smoke {
				if err := runSmokeTest(cmd, client, res.Name+":"+res.Tag); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "image name (default: binary filename)")
	cmd.Flags().StringVar(&tag, "tag", "latest", "image tag")
	cmd.Flags().StringVar(&fromFlag, "from", "", "base image to build on top of (overrides from in unikernel.toml)")
	cmd.Flags().BoolVar(&verify, "verify", false, "require a valid signature when pulling the base image")
	cmd.Flags().StringVar(&identity, "identity", "", "require a base image signature from this publisher identity")
	cmd.Flags().StringVar(&memory, "memory", "256M", "default VM memory")
	cmd.Flags().IntVar(&cpus, "cpus", 1, "default VM CPU count")
	cmd.Flags().StringArrayVar(&pkgs, "pkg", nil, "")
	cmd.Flags().StringVar(&pkgSource, "pkg-source", "", "")
	_ = cmd.Flags().MarkHidden("pkg")
	_ = cmd.Flags().MarkHidden("pkg-source")
	cmd.Flags().StringVar(&lang, "lang", "", "build from source directory with language driver (go, node, python, rust, raw)")
	cmd.Flags().StringVar(&pkgManager, "package-manager", "", "Node.js package manager (npm, pnpm, yarn, bun; overrides [build] package_manager)")
	cmd.Flags().StringVar(&platform, "platform", "", "target platform for cross-compilation (e.g. linux/amd64, linux/arm64)")
	cmd.Flags().StringVar(&sizeReportF, "size-report", "", "print what the image contains, grouped by program, npm module, Python distribution and top-level path: text or json")
	cmd.Flags().Lookup("size-report").NoOptDefVal = "text"
	cmd.Flags().StringVar(&sbomOut, "sbom", "", "also write the image's CycloneDX SBOM to this file (it is always stored with the image: see jerboa images sbom)")
	cmd.Flags().IntVar(&port, "port", 0, "default service port to publish (PORT:PORT; overrides [run] ports)")
	cmd.Flags().StringVarP(&configFile, "file", "f", "", "path to the unikernel.toml to use (default: <path>/unikernel.toml)")
	cmd.Flags().BoolVar(&noPreflight, "no-preflight", false, "skip optional CLI preflight diagnostics (ELF/platform and final guest validation remain mandatory)")
	cmd.Flags().BoolVar(&smoke, "smoke", false, "boot the image once after building to verify it starts (stops and removes the test VM afterwards)")
	cmd.Flags().BoolVar(&allow.unsandboxed, "allow-unsandboxed", false, "honor [build] sandbox = false from unikernel.toml: run the project's build steps directly on this machine, unconfined")
	cmd.Flags().BoolVar(&allow.network, "allow-build-network", false, "honor [build] network = true from unikernel.toml: let the project's [build] run commands reach the network")
	return cmd
}

// writeSBOM writes an SBOM to file, indented for reading.
func writeSBOM(file string, bom []byte) error {
	var out bytes.Buffer
	if err := json.Indent(&out, bom, "", "  "); err != nil {
		return fmt.Errorf("write sbom: %w", err)
	}
	out.WriteByte('\n')
	if err := os.WriteFile(file, out.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write sbom: %w", err)
	}
	return nil
}

// runBuildCommand executes a single shell command string in dir, writing output to w.
// Uses sh -c on Unix and cmd /c on Windows so arbitrary shell syntax works. The
// command runs in sb, with network access only when network is set.
func runBuildCommand(ctx context.Context, sb builder.Sandbox, network bool, dir, command string, w io.Writer) error {
	name, args := "sh", []string{"-c", command}
	if runtime.GOOS == "windows" {
		name, args = "cmd", []string{"/c", command}
	}
	cmd, done, err := sb.Command(ctx, builder.Step{Dir: dir, Network: network}, name, args...)
	if err != nil {
		return fmt.Errorf("run command: %w", err)
	}
	defer done()
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run command: %w", err)
	}
	return nil
}

// buildSingle handles a single-language build (no stages).
// Returns (binaryPath, programPath, entrypoint, args, env, cleanupBinary, error).
// programPath is the in-image guest path to run the binary from: the resolved
// program for lang="raw" and the runtime's package path for interpreted
// languages; empty runs flat at /program. entrypoint is non-empty for interpreted
// languages (e.g. "hi.js" for Node). args holds additional argv elements for
// lang="raw" builds (from [program].args). env holds runtime environment
// variables the driver requires (e.g. PYTHONPATH when pip installed packages).
// cleanupBinary is true only when binaryPath is a temporary build artifact the
// caller owns and must delete; it is false when binaryPath points into the
// package store (raw/interpreted runtimes), which must never be removed.
func buildSingle(cmd *cobra.Command, srcPath string, cfg *builder.Config, sandbox builder.Sandbox, langFlag string, pkgManagerFlag string, platformFlag string, fromRef string, pkgFiles *[]pkg.File, infoW io.Writer, subW io.Writer) (string, string, string, []string, map[string]string, bool, error) {
	var langHint builder.Lang
	var err error
	switch {
	case langFlag != "":
		langHint, err = builder.ParseLang(langFlag)
		if err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
		}
	case cfg != nil && cfg.LangHint() != builder.LangUnknown:
		langHint = cfg.LangHint()
		fmt.Fprintf(infoW, "using language from %s: %s\n", builder.ConfigFileName, langHint)
	}

	var buildPlatform builder.Platform
	if platformFlag != "" {
		buildPlatform, err = builder.ParsePlatform(platformFlag)
		if err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
		}
	}

	detected, err := builder.DetectLanguage(srcPath, langHint)
	if err != nil {
		// When building on top of a base image (from) without a language
		// marker (e.g. only [[copy]], [env] or [program] overrides), treat it
		// as a raw layer on top of the base image.
		if fromRef != "" && langHint == builder.LangUnknown {
			detected = builder.LangRaw
		} else {
			return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
		}
	}
	driver, err := builder.GetDriver(detected)
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
	}
	fmt.Fprintf(infoW, "detected language: %s\n", detected)

	var cfgEntrypoint string
	var buildArgs []string
	var buildRun []string
	var includePatterns []string
	var installScripts bool
	packageManager := pkgManagerFlag
	if cfg != nil {
		installScripts = cfg.Build.InstallScripts
		if packageManager == "" {
			packageManager = cfg.Build.PackageManager
		}
		cfgEntrypoint = cfg.Build.Entrypoint
		buildArgs = cfg.Build.Args
		buildRun = cfg.Build.Run
		includePatterns = cfg.Build.Include
	}
	include, err := builder.NewIncludeMatcher(includePatterns)
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
	}

	// Execute user-defined build commands (unikernel.toml [build] run = [...]).
	// These run before the driver packages the project — equivalent to RUN in a Dockerfile.
	// buildSandbox has checked that the operator allows the network.
	network := buildRunNetwork(cfg, sandbox)
	if len(buildRun) > 0 && !network && !sandbox.Off {
		fmt.Fprintln(infoW, "build commands run without network access; set [build] network = true and pass --allow-build-network to allow it")
	}
	for _, command := range buildRun {
		fmt.Fprintf(infoW, "$ %s\n", command)
		if err := runBuildCommand(cmd.Context(), sandbox, network, srcPath, command, subW); err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: run %q: %w", command, err)
		}
	}

	// Collect [[copy]] files after [build] run so build commands can generate
	// artifacts that [[copy]] places into the image.
	if cfg != nil && len(cfg.Copy) > 0 {
		copyFiles, err := collectCopyFiles(srcPath, cfg.Copy)
		if err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
		}
		*pkgFiles = append(*pkgFiles, copyFiles...)
	}

	result, err := driver.Build(cmd.Context(), srcPath, builder.Options{
		Entrypoint:     cfgEntrypoint,
		BuildArgs:      buildArgs,
		Platform:       buildPlatform,
		Output:         subW,
		InstallScripts: installScripts,
		PackageManager: packageManager,
		Sandbox:        sandbox,
	})
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build %s: %w", detected, err)
	}

	switch {
	case result.BinaryPath != "":
		// Compiled languages (go/rust) produce a temporary binary the caller owns.
		return result.BinaryPath, "", "", nil, nil, true, nil
	case result.SourceDir != "":
		var runtimeBinary string
		var programPath string
		var programArgs []string
		env := make(map[string]string)

		switch {
		case detected == builder.LangRaw:
			var progPath string
			if cfg != nil {
				progPath = cfg.Program.Path
				programArgs = cfg.Program.Args
			}
			if progPath == "" && fromRef == "" {
				return "", "", "", nil, nil, false, fmt.Errorf(
					"build: raw build needs a program: add [program] path = \"...\" to %s, or build on top of a base image with from",
					builder.ConfigFileName)
			}
			if progPath != "" {
				runtimeBinary, programPath, err = findProgramBinary(*pkgFiles, progPath)
				if err != nil {
					if fromRef != "" {
						// Program lives in the base image (e.g. /usr/local/bin/ruby).
						runtimeBinary = ""
						programPath = strings.TrimPrefix(filepath.ToSlash(progPath), "/")
					} else {
						return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
					}
				}
			}
		case fromRef != "":
			// Interpreted build on top of a base image (explicit or default):
			// the runtime binary comes from the base image; only the project
			// files and entrypoint are layered on top.
			runtimeBinary = ""
			programPath = ""
		default:
			return "", "", "", nil, nil, false, fmt.Errorf("build: %s build requires a base image (set from in %s or --from)", detected, builder.ConfigFileName)
		}

		// When building a raw image that explicitly declares [[copy]] and no
		// [build] include list, only the [[copy]] entries are packaged (so
		// config-only layers and raw official images do not pull in README.md
		// or unikernel.toml).
		collectAllSources := true
		if detected == builder.LangRaw && cfg != nil && len(cfg.Copy) > 0 && len(cfg.Build.Include) == 0 {
			collectAllSources = false
		}
		if collectAllSources {
			srcFiles, err := sourceFiles(result.SourceDir, detected, include)
			if err != nil {
				return "", "", "", nil, nil, false, fmt.Errorf("build: collect source files: %w", err)
			}
			if ep := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(result.Entrypoint)), "/"); result.Entrypoint != "" && !include.Match(ep) {
				return "", "", "", nil, nil, false, fmt.Errorf("build: [build] include does not match the entrypoint %q; add it to the allowlist", ep)
			}
			*pkgFiles = append(*pkgFiles, srcFiles...)
		}

		for k, v := range result.Env {
			env[k] = v
		}
		// runtimeBinary points into the package store (the raw program or the
		// node/python runtime); it must not be deleted after assembly.
		return runtimeBinary, programPath, result.Entrypoint, programArgs, env, false, nil
	default:
		return "", "", "", nil, nil, false, fmt.Errorf("build %s: driver returned empty result", detected)
	}
}

// stageResult holds the output of a completed build stage.
type stageResult struct {
	binaryPath  string
	programPath string
	entrypoint  string
	env         map[string]string
	sourceDir   string
	pkgFiles    []pkg.File
	// kept is a private copy of a compiled stage's output that a later
	// stage copies from, made as soon as the stage ended, and keptInfo that
	// copy as written. Later stages run in the same project and can write
	// there (every Go stage writes the same output path), so copy_from
	// takes the copy, which no build step can reach.
	kept     string
	keptInfo os.FileInfo
}

// copyFromGuestPath returns the in-image destination for a copy_from artifact.
// It honors an explicit dst (E2E finding F-032: dst was previously computed then
// discarded, so the artifact always landed at the source binary's basename),
// falling back to the source's basename and finally the produced binary's
// basename. The result is always a clean, slash-relative guest path.
func copyFromGuestPath(cf builder.CopyFromConfig, prevBinary string) string {
	dst := cf.Dst
	if dst == "" {
		dst = filepath.Base(cf.Src)
	}
	if dst == "" || dst == "." || dst == "/" {
		dst = filepath.Base(prevBinary)
	}
	return strings.TrimPrefix(filepath.ToSlash(dst), "/")
}

// buildAllow holds what the operator lets a project's unikernel.toml relax.
// The file comes with the project, as do the commands the sandbox confines,
// so its [build] sandbox = false and network = true take effect only when
// the operator also asks for them on the command line.
type buildAllow struct {
	unsandboxed bool // --allow-unsandboxed
	network     bool // --allow-build-network
}

// buildRunNetwork reports whether cfg's [build] run commands get the
// network: they run (a single-language build), confined, and the project
// asks for it.
func buildRunNetwork(cfg *builder.Config, sandbox builder.Sandbox) bool {
	return cfg != nil && cfg.Build.Network && len(cfg.Build.Run) > 0 && !cfg.HasStages() && !sandbox.Off
}

// buildSandbox returns the confinement for build steps, keeping them away
// from the daemon socket this command was pointed at and from changing the
// policy files. It fails when cfg relaxes the confinement in a way allow
// does not cover, naming the flag that would.
func buildSandbox(cfg *builder.Config, endpoint string, policy []string, allow buildAllow) (builder.Sandbox, error) {
	sandbox := cfg.BuildSandbox()
	if sandbox.Off && !allow.unsandboxed {
		return builder.Sandbox{}, fmt.Errorf("build: %s sets [build] sandbox = false, which runs the project's build steps directly on this machine, unconfined; rerun with --allow-unsandboxed to allow it", builder.ConfigFileName)
	}
	if buildRunNetwork(cfg, sandbox) && !allow.network {
		return builder.Sandbox{}, fmt.Errorf("build: %s sets [build] network = true, which lets the project's [build] run commands reach the network; rerun with --allow-build-network to allow it", builder.ConfigFileName)
	}
	path, ok := strings.CutPrefix(endpoint, "unix://")
	if (ok || !strings.Contains(endpoint, "://")) && path != "" {
		sandbox.Sockets = []string{path}
	}
	sandbox.ReadOnly = policy
	return sandbox, nil
}

// buildPolicyFiles returns the files that set how a build of srcPath is
// confined and what goes into its image: its unikernel.toml (and the one -f
// names) and its .unignore.
func buildPolicyFiles(srcPath, configFile string) []string {
	files := []string{
		filepath.Join(srcPath, builder.ConfigFileName),
		filepath.Join(srcPath, builder.UnignoreFile),
	}
	if configFile != "" {
		files = append(files, absPath(configFile))
	}
	return files
}

// buildPolicySnapshot records the policy files of a build: whether each
// existed, and the digest of its content.
type buildPolicySnapshot map[string]buildPolicyState

type buildPolicyState struct {
	exists bool
	digest [sha256.Size]byte
}

// snapshotBuildPolicy records files before the build steps run. Unconfined
// steps (--allow-unsandboxed) may change anything; nothing is recorded.
func snapshotBuildPolicy(sandbox builder.Sandbox, files []string) buildPolicySnapshot {
	if sandbox.Off {
		return nil
	}
	s := buildPolicySnapshot{}
	for _, f := range files {
		s[f] = readBuildPolicyState(f)
	}
	return s
}

// readBuildPolicyState reads what is at path now. An entry that is not a
// regular file (a link a step left, say) has the digest of its kind and
// link target, so it never matches a file's.
func readBuildPolicyState(path string) buildPolicyState {
	fi, err := os.Lstat(path)
	if err != nil {
		return buildPolicyState{}
	}
	if !fi.Mode().IsRegular() {
		target, _ := os.Readlink(path)
		return buildPolicyState{exists: true, digest: sha256.Sum256([]byte("non-regular " + fi.Mode().Type().String() + " " + target))}
	}
	data, err := os.ReadFile(path) //nolint:gosec // the project's own policy file
	if err != nil {
		return buildPolicyState{exists: true}
	}
	return buildPolicyState{exists: true, digest: sha256.Sum256(data)}
}

// check fails when a build step changed a policy file since the snapshot.
// A file a step created is removed, so the next build does not read it.
func (s buildPolicySnapshot) check() error {
	var changed []string
	for _, f := range slices.Sorted(maps.Keys(s)) {
		before, now := s[f], readBuildPolicyState(f)
		if before == now {
			continue
		}
		if !before.exists && now.exists {
			_ = os.Remove(f)
			changed = append(changed, f+" (created; removed)")
			continue
		}
		changed = append(changed, f)
	}
	if len(changed) > 0 {
		return fmt.Errorf("build: a build step changed the build's policy files, which build steps may not touch: %s; check the project before building it again", strings.Join(changed, ", "))
	}
	return nil
}

// describeBuildSandbox says how the build steps of cfg run, for every build.
func describeBuildSandbox(cfg *builder.Config, sandbox builder.Sandbox) string {
	d := sandbox.Describe()
	if buildRunNetwork(cfg, sandbox) {
		d += "; [build] run commands may reach the network"
	}
	return d
}

// buildStages processes multi-stage builds from unikernel.toml.
// Each stage is built independently. CopyFrom directives copy artifacts
// from previous stages. The final stage's output is used as the image binary.
// It returns (binaryPath, programPath, pkgFiles, cleanupBinary, cleanupKept,
// error), where programPath is the runtime's package path for an interpreted
// final stage and empty for a compiled one, and cleanupKept removes the
// private copies of stage outputs that pkgFiles may refer to, once the image
// is assembled.
func buildStages(cmd *cobra.Command, cfg *builder.Config, sandbox builder.Sandbox, srcPath string, pkgFiles []pkg.File, platformFlag, fromRef, pkgManagerFlag string, infoW io.Writer, subW io.Writer) (_ string, _ string, _ string, _ map[string]string, _ []pkg.File, _ bool, _ func(), err error) {
	stageOutputs := make(map[string]*stageResult)

	// The stages whose output a later stage copies from, and the private
	// directory their copies are kept in until the image is assembled.
	copiedFrom := map[string]bool{}
	for _, stage := range cfg.Stages {
		for _, cf := range stage.CopyFrom {
			copiedFrom[cf.Stage] = true
		}
	}
	var keepDir string
	cleanupKept := func() {
		if keepDir != "" {
			_ = os.RemoveAll(keepDir)
		}
	}
	defer func() {
		if err != nil {
			cleanupKept()
		}
	}()

	var buildPlatform builder.Platform
	if platformFlag != "" {
		buildPlatform, err = builder.ParsePlatform(platformFlag)
		if err != nil {
			return "", "", "", nil, nil, false, nil, fmt.Errorf("build: %w", err)
		}
	}

	include, err := builder.NewIncludeMatcher(cfg.Build.Include)
	if err != nil {
		return "", "", "", nil, nil, false, nil, fmt.Errorf("build: %w", err)
	}

	for i, stage := range cfg.Stages {
		fmt.Fprintf(infoW, "[stage %d/%d] Building %q (%s)...\n", i+1, len(cfg.Stages), stage.Name, stage.Lang)

		stageLang, err := builder.ParseLang(stage.Lang)
		if err != nil {
			return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: %w", stage.Name, err)
		}

		detected, err := builder.DetectLanguage(srcPath, stageLang)
		if err != nil {
			return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: %w", stage.Name, err)
		}
		driver, err := builder.GetDriver(detected)
		if err != nil {
			return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: %w", stage.Name, err)
		}

		var stagePkgs []pkg.File
		stagePkgs = append(stagePkgs, pkgFiles...)

		for _, cf := range stage.CopyFrom {
			prev, ok := stageOutputs[cf.Stage]
			if !ok {
				return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: copy_from references unknown stage %q", stage.Name, cf.Stage)
			}
			if prev.binaryPath == "" {
				return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: copy_from stage %q has no binary output", stage.Name, cf.Stage)
			}
			var reference *pkg.Reference
			for _, f := range prev.pkgFiles {
				if f.HostPath == prev.binaryPath {
					reference = f.Reference
					break
				}
			}
			hostPath, walked := prev.binaryPath, os.FileInfo(nil)
			if prev.kept != "" {
				hostPath, walked = prev.kept, prev.keptInfo
			}
			stagePkgs = append(stagePkgs, pkg.File{
				HostPath:  hostPath,
				Reference: reference,
				GuestPath: copyFromGuestPath(cf, prev.binaryPath),
				Mode:      0o755,
				Walked:    walked,
			})
		}

		var driverPkgPaths []string
		for _, pf := range stagePkgs {
			driverPkgPaths = append(driverPkgPaths, pf.HostPath)
		}

		stagePkgManager := pkgManagerFlag
		if stagePkgManager == "" {
			stagePkgManager = cfg.Build.PackageManager
		}
		result, err := driver.Build(cmd.Context(), srcPath, builder.Options{
			Entrypoint:     stage.Entrypoint,
			BuildArgs:      stage.Args,
			PkgFiles:       driverPkgPaths,
			Platform:       buildPlatform,
			Output:         subW,
			InstallScripts: cfg.Build.InstallScripts,
			PackageManager: stagePkgManager,
			Sandbox:        sandbox,
		})
		if err != nil {
			return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q (%s): %w", stage.Name, stage.Lang, err)
		}

		switch {
		case result.BinaryPath != "":
			// Record the output now, before a later stage can touch it.
			walked, err := os.Lstat(result.BinaryPath)
			if err != nil {
				return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: %w", stage.Name, err)
			}
			if !walked.Mode().IsRegular() {
				return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: the build output %s is not a regular file: did a build step replace it?", stage.Name, result.BinaryPath)
			}
			res := &stageResult{binaryPath: result.BinaryPath, pkgFiles: stagePkgs}
			if copiedFrom[stage.Name] {
				if keepDir == "" {
					if keepDir, err = os.MkdirTemp("", "jerboa-stages-*"); err != nil {
						return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: %w", stage.Name, err)
					}
				}
				res.kept = filepath.Join(keepDir, strconv.Itoa(i))
				if res.keptInfo, err = keepStageOutput(result.BinaryPath, walked, res.kept); err != nil {
					return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: %w", stage.Name, err)
				}
			}
			stageOutputs[stage.Name] = res
		case result.SourceDir != "":
			if fromRef == "" && i == len(cfg.Stages)-1 {
				return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: interpreted stage requires a base image (set from in %s or --from)", stage.Name, builder.ConfigFileName)
			}
			srcFiles, err := sourceFiles(result.SourceDir, detected, include)
			if err != nil {
				return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: collect source files: %w", stage.Name, err)
			}
			stagePkgs = append(stagePkgs, srcFiles...)
			stageOutputs[stage.Name] = &stageResult{
				entrypoint: result.Entrypoint,
				env:        result.Env,
				sourceDir:  result.SourceDir,
				pkgFiles:   stagePkgs,
			}
		default:
			return "", "", "", nil, nil, false, nil, fmt.Errorf("build stage %q: driver returned empty result", stage.Name)
		}
	}

	finalStage := cfg.Stages[len(cfg.Stages)-1]
	finalResult := stageOutputs[finalStage.Name]
	if finalResult == nil {
		return "", "", "", nil, nil, false, nil, fmt.Errorf("build: final stage %q has no output", finalStage.Name)
	}

	return finalResult.binaryPath, finalResult.programPath, finalResult.entrypoint, finalResult.env, finalResult.pkgFiles, finalResult.sourceDir == "", cleanupKept, nil
}

// keepStageOutput copies a stage's output at src, which must still be the
// regular file walked recorded, to a new private file at dst with the
// output's permissions, and returns the copy's information.
func keepStageOutput(src string, walked os.FileInfo, dst string) (os.FileInfo, error) {
	in, info, err := builder.OpenRegular(src)
	if err != nil {
		return nil, fmt.Errorf("keep the build output: %w", err)
	}
	defer func() { _ = in.Close() }()
	if !os.SameFile(walked, info) {
		return nil, fmt.Errorf("keep the build output: %s changed after the stage ended: did a build step replace it?", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the build's private directory
	if err != nil {
		return nil, fmt.Errorf("keep the build output: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return nil, fmt.Errorf("keep the build output: %w", err)
	}
	if err := out.Close(); err != nil {
		return nil, fmt.Errorf("keep the build output: %w", err)
	}
	if err := os.Chmod(dst, info.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("keep the build output: %w", err)
	}
	kept, err := os.Lstat(dst)
	if err != nil {
		return nil, fmt.Errorf("keep the build output: %w", err)
	}
	return kept, nil
}

// sourceDateEpoch returns SOURCE_DATE_EPOCH (seconds since the Unix epoch) as
// an RFC 3339 time, or "" when it is unset or invalid. Reproducible-build
// tooling sets it so the image manifest carries a fixed creation time.
func sourceDateEpoch() string {
	v := strings.TrimSpace(os.Getenv("SOURCE_DATE_EPOCH"))
	if v == "" {
		return ""
	}
	secs, err := strconv.ParseInt(v, 10, 64)
	if err != nil || secs < 0 {
		return ""
	}
	return time.Unix(secs, 0).UTC().Format(time.RFC3339)
}

// requireBuildProcess refuses a build that sets [program] user, cwd or fork
// when the daemon does not apply them: a daemon from before them drops the
// fields, and the image it would make (postgres without fork) builds fine and
// fails at start.
func requireBuildProcess(ctx context.Context, client *api.Client, program builder.ProgramConfig) error {
	if program.User == "" && program.Cwd == "" && program.Fork == 0 {
		return nil
	}
	info, err := client.DaemonInfo(ctx)
	if err != nil {
		return fmt.Errorf("build: ask the daemon whether it applies [program] user, cwd and fork: %w", err)
	}
	if !info.BuildProcess {
		return fmt.Errorf("build: the daemon (jerboad %s) does not apply [program] user, cwd and fork, which unikernel.toml sets: restart it from this release of Jerboa (jerboa daemon restart)", info.Version)
	}
	return nil
}

// The target travels with a build context, without mutating process environment.
type packagePlatformKey struct{}

func packageArchFor(ctx context.Context) string {
	if arch, ok := ctx.Value(packagePlatformKey{}).(string); ok {
		return arch
	}
	return pkg.ArchSlug()
}

func packageReferences(files []pkg.File) []pkg.Reference {
	refs := []pkg.Reference{}
	seen := map[string]bool{}
	for _, f := range files {
		if f.Reference != nil {
			r := *f.Reference
			key := r.Source + "/" + r.Name + ":" + r.Version + "/" + r.Platform
			if !seen[key] {
				seen[key] = true
				refs = append(refs, r)
			}
		}
	}
	return refs
}

// requireTemplates refuses a build that has [templates] when the daemon does
// not apply them: a daemon from before them would build the image with the
// template files as they are, which run unrendered.
func requireTemplates(ctx context.Context, client *api.Client, templates *imageconfig.Spec) error {
	if templates == nil {
		return nil
	}
	info, err := client.DaemonInfo(ctx)
	if err != nil {
		return fmt.Errorf("build: ask the daemon whether it applies [templates]: %w", err)
	}
	if !info.Templates {
		return fmt.Errorf("build: the daemon (jerboad %s) does not apply [templates], which unikernel.toml sets: restart it from this release of Jerboa (jerboa daemon restart)", info.Version)
	}
	return nil
}
