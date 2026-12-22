package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/netconst"
	regclient "github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/recipe"
	"github.com/AitorConS/jerboa/internal/signing"
)

func newRunCmd(socketPath *string) *cobra.Command {
	var (
		memory      string
		cpus        int
		ports       []string
		envs        []string
		envFile     string
		name        string
		rm          bool
		volumes     []string
		attach      bool
		raw         bool
		detach      bool
		ipAddr      string
		network     string
		emulateX86  bool
		healthCheck string
		restart     string
		verify      string
		cpuShares   uint64
		memoryMax   string
		diskIOPS    uint64
		diskBPS     string

		diskIOEngine string
		volumeCache  string
		pullPolicy   string
	)
	cmd := &cobra.Command{
		Use:   "run <image>",
		Short: "Create and start a unikernel VM (image = path or name:tag)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			imgArg := args[0]
			// A file path is sent to the daemon as a direct image path; a
			// name:tag reference is resolved by the daemon against its store.
			imageRef, imagePath, err := splitImageArg(imgArg)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			// The daemon resolves paths from its own working directory.
			if imagePath != "" {
				if abs, absErr := filepath.Abs(imagePath); absErr == nil {
					imagePath = abs
				}
			}

			// The flags that decide how the image is found and checked are
			// read before anything reaches the daemon.
			if err := checkImageFlags(imageRef, verify, pullPolicy); err != nil {
				return fmt.Errorf("run: %w", err)
			}

			portMaps, err := api.ParsePortMaps(ports)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			// --port without --network is decided by the daemon, which knows
			// its own platform: on Linux the VM joins the default
			// network, which the daemon creates on first use.
			// A VM needs at least one CPU. Rejecting an explicit non-positive value
			// also disambiguates "flag omitted" (inherit the image's baked default)
			// from "explicitly requested", which both map to CPUs == 0 on the wire.
			if cmd.Flags().Changed("cpus") && cpus < 1 {
				return fmt.Errorf("run: --cpus must be at least 1")
			}
			if err := naming.ValidateVMName(name); err != nil {
				return fmt.Errorf("run: --name: %w", err)
			}
			// 0 is what the API takes for "no weight": a flag set to it
			// would silently mean the default, not a weight of zero.
			if cmd.Flags().Changed("cpu-shares") && (cpuShares < 1 || cpuShares > maxCPUShares) {
				return fmt.Errorf("run: --cpu-shares %d is out of range: want 1-%d", cpuShares, maxCPUShares)
			}

			// Refused here, before the daemon is asked for anything.
			var restartSpec api.RestartSpec
			if restart != "" {
				if restartSpec, err = parseRestartPolicy(restart); err != nil {
					return fmt.Errorf("run: %w", err)
				}
			}

			env, err := buildEnv(envs, envFile)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}

			volSpecs, copies, shares, err := resolveRunVolumes(volumes)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}

			if ipAddr != "" {
				if net.ParseIP(ipAddr) == nil {
					return fmt.Errorf("run: invalid IP address %q", ipAddr)
				}
				if network == "" {
					return fmt.Errorf("run: --ip requires --network")
				}
			}

			var (
				gwIP      string
				subnetMsk string
			)
			// "none" and "default" are resolved by the daemon: the first is
			// no network, the second is created when it does not exist yet.
			if network != "" && network != netconst.NoNetwork && network != netconst.DefaultNetwork {
				client, err := api.Dial(*socketPath)
				if err != nil {
					return fmt.Errorf("run: connect to daemon: %w", err)
				}
				netInfo, err := client.NetworkGet(cmd.Context(), network)
				if err != nil {
					return fmt.Errorf("run: network %q not found: %w", network, err)
				}
				gwIP = netInfo.Gateway
				subnetMsk = extractMask(netInfo.Subnet)
				if ipAddr != "" && gwIP == "" {
					gwIP = gatewayIP(ipAddr)
				}
				_ = client.Close()
			}

			if cmd.Flags().Changed("attach") {
				detach = false
			}

			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("run: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()
			// Before an image is pulled for a run that cannot happen.
			if err := requireSharedFolders(cmd, client, shares); err != nil {
				return fmt.Errorf("run: %w", err)
			}

			// Leave Memory/CPUs unset unless the user passed the flag, so the
			// daemon can inherit the image's baked [run] defaults. An explicit
			// flag always wins; absent that, the manifest value applies; absent
			// both, the daemon falls back to 256M / 1 CPU.
			reqMemory := ""
			if cmd.Flags().Changed("memory") {
				reqMemory = memory
			}
			reqCPUs := 0
			if cmd.Flags().Changed("cpus") {
				reqCPUs = cpus
			}

			params := api.RunParams{
				EmulateX86:  emulateX86,
				ImagePath:   imagePath,
				Memory:      reqMemory,
				CPUs:        reqCPUs,
				NetworkName: network,
				Env:         env,
				Name:        name,
				AutoRemove:  rm,
				// run --attach --rm owns its VM from the run on: if this
				// command dies before it attaches, the daemon stops the VM.
				StopOnLeave:   rm && attach,
				Volumes:       volSpecs,
				SharedFolders: shares,
				Attach:        !detach,
				IPAddress:     ipAddr,
				// A user-supplied --ip is a static address the daemon must reserve
				// and conflict-check. Dynamic addresses are allocated by the daemon.
				StaticIP:   cmd.Flags().Changed("ip"),
				GatewayIP:  gwIP,
				SubnetMask: subnetMsk,
			}
			if cpuShares > 0 {
				params.CPUShares = cpuShares
			}
			if memoryMax != "" {
				memBytes, err := parseByteSize("memory-max", memoryMax)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.MemoryMax = memBytes
			}
			if diskIOPS > 0 {
				params.DiskIOPS = diskIOPS
			}
			params.DiskIOEngine = diskIOEngine
			params.VolumeCache = volumeCache
			if diskBPS != "" && diskBPS != "0" {
				bps, err := parseByteSize("disk-bps", diskBPS)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.DiskBPS = bps
			}
			if healthCheck != "" {
				hc, err := parseHealthCheck(healthCheck)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.HealthCheck = &hc
			}
			if restart != "" {
				params.Restart = &restartSpec
			}
			params.PortMaps = portMaps

			// Every check above is local or about the network: only now is the
			// daemon asked for the image, and pulls it when it is missing.
			storedDigest := ""
			if imageRef != "" {
				imageRef, storedDigest, err = ensureImage(cmd, *socketPath, imageRef, pullPolicy, isEnforce(verify))
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
			}

			// The image is run by the name:tag given, so its own manifest
			// supplies the run defaults; the digest that was verified is sent
			// along and the daemon refuses to run any other disk. Running by
			// the digest instead would take the defaults from the disk's
			// shared manifest, which another tag of the same disk wrote.
			expectedDigest := ""
			if verify != "off" && imageRef != "" {
				expectedDigest = storedDigest
				if expectedDigest == "" {
					digest, err := imageDigest(cmd, socketPath, imageRef)
					if err != nil {
						return err
					}
					expectedDigest = digest
				}
			}
			if err := verifyImageSignature(cmd, socketPath, imageRef, expectedDigest, verify); err != nil {
				return err
			}
			params.Image = imageRef
			// Set by --verify: the disk whose signature was checked.
			params.ExpectedDigest = expectedDigest

			// Host folders are copied last, when nothing local is left to
			// refuse the run; a run the daemon refuses, or one interrupted
			// before its VM is registered, removes them.
			runCtx, stopSignals := copyInterruptible(cmd, len(copies) > 0)
			copied, dropCopies, err := makeCopyVolumes(cmd, socketPath, client, copies)
			if err != nil {
				stopSignals()
				return fmt.Errorf("run: %w", err)
			}
			params.Volumes = append(params.Volumes, copied...)

			startTime := time.Now()
			info, err := client.Run(runCtx, params)
			stopSignals()
			if err != nil {
				dropCopies()
				return fmt.Errorf("run: %w", err)
			}
			startElapsed := time.Since(startTime)
			for _, n := range info.Notices {
				fmt.Fprintf(cmd.ErrOrStderr(), "notice: %s\n", n)
			}

			if attach {
				// Collect the serial stream so known guest failure signatures can
				// be explained once the VM stops (see hints.go).
				collector := newHintCollector(guestOutput(cmd.OutOrStdout(), raw))
				vmName := info.Name
				if vmName == "" {
					vmName = info.ID
				}
				// Ctrl-C or SIGTERM: with --rm the VM is this command's, and
				// the first one stops it (and --rm removes it) instead of
				// leaving it running; without --rm the command leaves and
				// the VM goes on.
				sigs := make(chan os.Signal, 2)
				signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
				var (
					attachCtx context.Context
					endWatch  func()
					left      func() os.Signal
				)
				if rm {
					attachCtx, endWatch, left = stopOnInterrupt(cmd.Context(), sigs, cmd.ErrOrStderr(), vmName, func(ctx context.Context) error {
						stopClient, err := api.Dial(*socketPath)
						if err != nil {
							return fmt.Errorf("connect to daemon: %w", err)
						}
						defer func() { _ = stopClient.Close() }()
						return stopClient.Stop(ctx, info.ID, false)
					})
				} else {
					attachCtx, endWatch, left = leaveOnInterrupt(cmd.Context(), sigs)
				}
				defer func() {
					signal.Stop(sigs)
					endWatch()
				}()
				attachVM := client.Attach
				if rm {
					attachVM = client.AttachOwned
				}
				err := attachVM(attachCtx, info.ID, collector)
				if sig := left(); err != nil && sig != nil {
					// The user cut the attach short: what is left to say is
					// what becomes of the VM, not how the stream ended.
					return leftAttach(cmd.ErrOrStderr(), vmName, rm, sig)
				}
				// A program that failed is the case hints are for: they are
				// printed before the attach error, not instead of it. An
				// attach that ended otherwise (a dropped connection) leaves
				// the program running, unless the run asked for --rm: the
				// daemon then stops the VM.
				collector.PrintHintsAfter(cmd.ErrOrStderr(), err)
				if err != nil {
					return fmt.Errorf("run: attach: %w", err)
				}
				return nil
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", info.ID)
			fmt.Fprintf(cmd.ErrOrStderr(), "Started in %s\n", formatDuration(startElapsed))
			return nil
		},
	}
	cmd.Flags().StringVar(&memory, "memory", "256M", "VM memory (e.g. 256M, 1G)")
	cmd.Flags().IntVar(&cpus, "cpus", 1, "number of virtual CPUs")
	cmd.Flags().StringArrayVarP(&ports, "port", "p", nil, "publish port(s): [bindaddr:]host:guest[/tcp|udp] (repeatable; on Linux, without --network the VM joins the \"default\" network)")
	cmd.Flags().StringArrayVarP(&envs, "env", "e", nil, "set environment variable KEY=VALUE (repeatable)")
	cmd.Flags().StringVar(&envFile, "env-file", "", "read environment variables from file (one KEY=VALUE per line)")
	cmd.Flags().StringVar(&name, "name", "", "assign a name to the VM instance")
	cmd.Flags().BoolVar(&rm, "rm", false, "automatically remove the VM when it stops; with --attach, the VM is also stopped when this command is interrupted or goes away")
	cmd.Flags().StringArrayVarP(&volumes, "volume", "v", nil, "mount a volume: name:/guestpath[:ro]; share a host folder live: ./dir:/guestpath[:ro]; or copy one into a volume of the VM's own: ./dir:/guestpath:copy[,ro] (repeatable)")
	cmd.Flags().BoolVar(&attach, "attach", false, "attach to VM serial console (blocks until VM stops)")
	cmd.Flags().BoolVar(&raw, "raw", false, "print the serial console unfiltered, terminal control sequences included")
	cmd.Flags().BoolVarP(&detach, "detach", "d", true, "run VM in the background")
	cmd.Flags().StringVar(&ipAddr, "ip", "", "static IP address (requires --network)")
	cmd.Flags().StringVar(&network, "network", "", "network name to attach (managed by 'jerboa network'), or \"none\" for no network; on Linux a VM that publishes ports without one joins the \"default\" network, created on first use")
	cmd.Flags().BoolVar(&emulateX86, "emulate-x86", false, "emulate an x86 image (not available: Spark runs only guests of the host's architecture)")
	cmd.Flags().StringVar(&healthCheck, "health-check", "", "health check: tcp:PORT or http:PORT:/path")
	cmd.Flags().StringVar(&restart, "restart", "", "restart policy: never, on-failure[:max-retries] or always[:max-retries]")
	cmd.Flags().StringVar(&verify, "verify", "off", "image signature verification: off, warn, enforce (a jerboa sign signature, else the Sigstore signatures of a pulled image, checked as jerboa pull --verify checks them)")
	cmd.Flags().StringVar(&pullPolicy, "pull", pullMissing, "pull the image from its registry: missing (when it is not stored here), always, or never")
	cmd.Flags().Uint64Var(&cpuShares, "cpu-shares", 0, "CPU weight (1-10000; Linux cgroup, macOS scheduler priority)")
	cmd.Flags().StringVar(&memoryMax, "memory-max", "", "memory limit (e.g. 512M; Linux hard limit, macOS RSS watchdog)")
	cmd.Flags().Uint64Var(&diskIOPS, "disk-iops", 0, "disk I/O throttle: max IOPS for boot disk (0=no limit)")
	cmd.Flags().StringVar(&diskBPS, "disk-bps", "", "disk I/O throttle: max bytes/sec for boot disk (e.g. 10M, 0=no limit)")
	cmd.Flags().StringVar(&diskIOEngine, "disk-io-engine", "", "host block I/O engine: sync (default; Spark refuses async)")
	cmd.Flags().StringVar(&volumeCache, "volume-cache", "", "volume flush handling: writeback (default, guest fsync is durable; Spark refuses unsafe)")
	return cmd
}

// splitImageArg classifies an image argument. A filesystem path is returned as
// imagePath (validated not to be a raw ELF binary); a name:tag reference is
// returned as imageRef for the daemon to resolve against its store.
func splitImageArg(imgArg string) (imageRef, imagePath string, err error) {
	// A registry reference such as aitorcons/web:v1 names a stored image even
	// though it contains a slash; anything with a path prefix is a file.
	if _, statErr := os.Stat(imgArg); statErr != nil && !isFilePath(imgArg) {
		return imgArg, "", nil
	}
	if isFilePath(imgArg) {
		if err := rejectELF(imgArg); err != nil {
			return "", "", err
		}
		return "", imgArg, nil
	}
	return imgArg, "", nil
}

// rejectELF returns an error if path is an ELF binary instead of a disk image.
func rejectELF(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return nil // let the daemon report the real error
	}
	defer func() { _ = f.Close() }()
	magic := make([]byte, 4)
	if _, err := f.Read(magic); err != nil {
		return nil
	}
	if magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F' {
		return fmt.Errorf("%s is an ELF binary, not a bootable disk image.\nRun 'jerboa build --name <name> %s' first, then 'jerboa run <name>:latest'", path, path)
	}
	return nil
}

func isFilePath(s string) bool {
	if strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, ".") {
		return true
	}
	// Windows absolute paths: C:\ or C:/
	return len(s) >= 3 && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

// maxCPUShares is the largest CPU weight, cgroup v2's cpu.weight.
const maxCPUShares = 10000

// buildEnv merges -e flags with an optional --env-file, in Docker's format:
// one KEY=VALUE per line, the value taken literally (quotes included); lines
// that are empty or start with # are ignored, and a KEY without "=" takes
// its value from this shell's environment, or is left out when it has none
// (as -e KEY does). A flag overrides a line of the file.
func buildEnv(envFlags []string, envFile string) ([]string, error) {
	result := make([]string, 0, len(envFlags))

	if envFile == "" {
		return checkEnvUTF8(mergeEnv(fromHostEnv(envFlags)))
	}
	f, err := os.Open(envFile)
	if err != nil {
		return nil, fmt.Errorf("open env-file %s: %w", envFile, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	n := 0
	for scanner.Scan() {
		n++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, _ := strings.Cut(line, "=")
		if strings.ContainsFunc(key, unicode.IsSpace) {
			hint := ""
			if strings.HasPrefix(key, "export ") || strings.HasPrefix(key, "export\t") {
				hint = ": drop \"export\", an env-file is not a shell script"
			}
			return nil, fmt.Errorf("env-file %s line %d: variable name %q contains whitespace (want KEY=VALUE)%s", envFile, n, key, hint)
		}
		if err := naming.CheckEnvName(key); err != nil {
			return nil, fmt.Errorf("env-file %s line %d: %w", envFile, n, err)
		}
		result = append(result, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read env-file %s: %w", envFile, err)
	}
	return checkEnvUTF8(mergeEnv(fromHostEnv(append(result, envFlags...))))
}

// checkEnvUTF8 refuses a variable whose name a VM cannot take, or that is
// not valid UTF-8, before it is sent:
// the request to the daemon is JSON, which would replace the invalid bytes
// with U+FFFD and start the VM with a value the user never gave. The error
// names the variable, never the value: it may be a secret.
func checkEnvUTF8(env []string) ([]string, error) {
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !utf8.ValidString(key) {
			return nil, fmt.Errorf("an environment variable name is not valid UTF-8 (%q)", strings.ToValidUTF8(key, "?"))
		}
		// The daemon refuses the name too; here it is refused before
		// anything is asked of it.
		if err := naming.CheckEnvName(key); err != nil {
			return nil, err
		}
		if !utf8.ValidString(kv) {
			return nil, fmt.Errorf("environment variable %s: its value is not valid UTF-8", key)
		}
	}
	return env, nil
}

// fromHostEnv resolves each KEY without "=" from this process's environment,
// as Docker does, and drops it when the variable is not set.
func fromHostEnv(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if strings.Contains(v, "=") {
			out = append(out, v)
			continue
		}
		if val, ok := os.LookupEnv(v); ok {
			out = append(out, v+"="+val)
		}
	}
	return out
}

func mergeEnv(values []string) []string {
	out := []string{}
	positions := map[string]int{}
	for _, value := range values {
		key, _, _ := strings.Cut(value, "=")
		if i, ok := positions[key]; ok {
			out[i] = value
		} else {
			positions[key] = len(out)
			out = append(out, value)
		}
	}
	return out
}

// parseVolumePortString parses a port spec string into a wire port map.
// Shared with compose.go within the same package.
func parseVolumePortString(s string) (api.PortMapSpec, error) {
	return api.ParsePortMap(s)
}

func volumeStorePath(storePath string) string {
	// Volumes live alongside images but in their own subdirectory.
	idx := strings.LastIndexAny(storePath, "/\\")
	if idx < 0 {
		return "volumes"
	}
	return storePath[:idx+1] + "volumes"
}

// gatewayIP derives a gateway address from a guest IP.
// For a /24 subnet, the gateway is the first host address (x.y.z.1).
// If ipAddr is empty, returns empty.
func gatewayIP(ipAddr string) string {
	if ipAddr == "" {
		return ""
	}
	ip := net.ParseIP(ipAddr)
	if ip == nil {
		return ""
	}
	ip = ip.To4()
	if ip == nil {
		return ""
	}
	ip[3] = 1
	return ip.String()
}

func extractMask(cidr string) string {
	parts := strings.SplitN(cidr, "/", 2)
	if len(parts) == 2 {
		return parts[1]
	}
	return "24"
}

func parseHealthCheck(s string) (api.HealthCheckSpec, error) { return api.ParseHealthCheck(s) }
func parseRestartPolicy(s string) (api.RestartSpec, error)   { return api.ParseRestartPolicy(s) }

// verifyImageSignature checks the signature of a daemon-stored image (by its
// disk digest, looked up when digest is empty) according to the policy.
// File-path runs (empty imageRef) have no store reference to verify.
func verifyImageSignature(cmd *cobra.Command, endpoint *string, imageRef, digest, verifyFlag string) error {
	policy, err := signing.ParseVerifyPolicy(verifyFlag)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if policy == signing.VerifyOff {
		return nil
	}
	if imageRef == "" {
		if policy == signing.VerifyEnforce {
			return fmt.Errorf("run: verify: signature verification requires a name:tag image, not a file path")
		}
		return nil
	}

	if digest == "" {
		digest, err = imageDigest(cmd, endpoint, imageRef)
		if err != nil {
			if policy == signing.VerifyEnforce {
				return fmt.Errorf("run: verify: %w", err)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: verify: %v\n", err)
			return nil
		}
	}

	sigStore, err := signing.NewStore(signingStorePath())
	if err != nil {
		if policy == signing.VerifyEnforce {
			return fmt.Errorf("run: verify: open signing store: %w", err)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: verify: open signing store: %v\n", err)
		return nil
	}

	// A signature made here with jerboa sign is checked first; without
	// one, the Sigstore signatures a registry holds for the recipe the
	// image was pulled from, as jerboa pull checks them.
	sig, verifyErr := sigStore.VerifyDigest(digest)
	if verifyErr == nil && sig == nil {
		verifyErr = verifyPulledSignature(cmd, *endpoint, imageRef, digest)
	}
	if verifyErr != nil {
		if policy == signing.VerifyWarn {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: verify: %v\n", verifyErr)
			return nil
		}
		return fmt.Errorf("run: verify: %w", verifyErr)
	}
	return nil
}

// verifyPulledSignature checks the Sigstore signatures of the stored image
// imageRef, whose disk is digest, against the registry it was pulled from:
// the policy's rule, the remembered signer, else the registry's record of
// its publisher (see attest.Store.VerifyStored). The signatures are of the
// image's recipe, so the recipe the daemon holds must be the one whose
// digest is recorded for the image and must name digest as its disk.
func verifyPulledSignature(cmd *cobra.Command, endpoint, imageRef, digest string) error {
	notSigned := fmt.Errorf("no signature found for %s: it has no signature from jerboa sign", imageRef)
	ref, err := naming.ParseImageReference(imageRef)
	if err != nil {
		return fmt.Errorf("%w, and it is not a registry image (namespace/repository[:tag]) whose Sigstore signatures can be checked", notSigned)
	}
	c, err := api.Dial(endpoint)
	if err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}
	defer func() { _ = c.Close() }()
	m, err := c.ImageGet(cmd.Context(), imageRef)
	if err != nil {
		return err
	}
	if m.Recipe == "" {
		return fmt.Errorf("%w, and it was not pulled from a registry, so it has no Sigstore signatures", notSigned)
	}
	data, err := c.ImageRecipe(cmd.Context(), imageRef)
	if err != nil {
		return fmt.Errorf("read the recipe of %s: %w", imageRef, err)
	}
	r, err := recipe.Parse(data)
	if err != nil {
		return fmt.Errorf("the recipe of %s: %w", imageRef, err)
	}
	if got := image.DigestSHA256(data); got != m.Recipe {
		return fmt.Errorf("the daemon holds recipe %s for %s, not %s", got, imageRef, m.Recipe)
	}
	if r.DiskDigest != digest {
		return fmt.Errorf("the recipe of %s names disk %s, not %s", imageRef, r.DiskDigest, digest)
	}
	if _, err := signingStore().VerifyStored(cmd.Context(), ref, m.Recipe); err != nil {
		if unreachable(err) {
			// Most often a name given here (jerboa tag) that points at a
			// registry that is not running: the signatures are looked up
			// where the name points, not where the image came from.
			return fmt.Errorf("the registry %s did not answer, so the signatures of %s cannot be checked: "+
				"they are looked up at the registry its name points to; run it by the name it was pulled as, "+
				"or sign it here with jerboa sign (%v)", ref.Registry, imageRef, rootCause(err))
		}
		if status, ok := notARegistry(err); ok {
			// The same mistake when something else listens there
			// (localhost:5000 on a Mac is AirPlay): an HTTP error without
			// the registry's own error body.
			return fmt.Errorf("the server at %s answered HTTP %d (%s), not as a Jerboa registry, so the signatures of %s cannot be checked: "+
				"they are looked up at the registry its name points to; run it by the name it was pulled as, "+
				"or sign it here with jerboa sign", ref.Registry, status, http.StatusText(status), imageRef)
		}
		return err
	}
	return nil
}

// unreachable reports whether err is a failure to reach a server at all
// (refused, no route, a name that does not resolve, a dial timeout), not an
// answer from it.
func unreachable(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &op) || errors.As(err, &dns)
}

// notARegistry reports whether err is an HTTP error answered without the
// registry's error body, and its status: the server is something else.
func notARegistry(err error) (int, bool) {
	var re *regclient.Error
	if errors.As(err, &re) && re.Code == "HTTP" {
		return re.Status, true
	}
	return 0, false
}

// rootCause is the innermost error of a chain: "connection refused" rather
// than every layer that wrapped it.
func rootCause(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// parseByteSize parses a binary byte size such as "512M", "1G", "10MB" or
// "10MiB". flag names the flag being parsed so the error points at it.
func parseByteSize(flag, s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	s = strings.TrimSpace(strings.ToUpper(s))
	// Accept the "B", "iB" and "iB"-style spellings users type: 10M, 10MB, 10MiB.
	if strings.HasSuffix(s, "B") {
		s = strings.TrimSuffix(s, "B")
		s = strings.TrimSuffix(s, "I")
	}
	multiplier := int64(1)
	switch {
	case strings.HasSuffix(s, "G"):
		multiplier = 1024 * 1024 * 1024
		s = strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "M"):
		multiplier = 1024 * 1024
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		multiplier = 1024
		s = strings.TrimSuffix(s, "K")
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid value %q (use e.g. 512M, 1G)", flag, s)
	}
	if val <= 0 {
		return 0, fmt.Errorf("%s: must be positive, got %d", flag, val)
	}
	if val > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("%s: %s is too large", flag, s)
	}
	return val * multiplier, nil
}

const (
	pullMissing = "missing"
	pullAlways  = "always"
	pullNever   = "never"
)

// ensureImage makes sure the daemon stores the image a run names, pulling
// it as jerboa pull does when policy asks for it: always, or when the store
// does not hold it (missing). It returns the name:tag to run, which after a
// pull is the one the daemon stored (a digest reference is stored under a
// tag made from the digest), and its disk digest when it was looked up
// (empty with --pull never). A name that is not a registry reference
// (namespace/repository) can only be a local image. Any other failure to
// look the image up ends the run there.
func ensureImage(cmd *cobra.Command, endpoint, ref, policy string, requireSigned bool) (string, string, error) {
	if policy == pullNever {
		return ref, "", nil
	}
	if policy == pullMissing {
		c, err := api.Dial(endpoint)
		if err != nil {
			return "", "", fmt.Errorf("connect to daemon: %w", err)
		}
		m, err := c.ImageGet(cmd.Context(), ref)
		_ = c.Close()
		switch {
		case err == nil:
			if m.DiskDigest == "" {
				return "", "", fmt.Errorf("the daemon reported no disk digest for %s", ref)
			}
			return ref, m.DiskDigest, nil
		case isMethodNotFound(err):
			// A daemon without an image store: the run reports what it can do.
			return ref, "", nil
		case !api.IsNotFound(err):
			return "", "", err
		}
	}
	if _, err := naming.ParseImageReference(ref); err != nil {
		if policy == pullAlways {
			return "", "", fmt.Errorf("--pull always: %w", err)
		}
		return "", "", fmt.Errorf("image %s is not stored here, and it is not a registry reference to pull (namespace/repository[:tag]): build it with jerboa build, or check the name with jerboa images", ref)
	}
	// Under --verify enforce an unsigned image is refused before it is
	// downloaded, as jerboa pull --verify refuses it.
	res, err := pullImage(cmd, endpoint, ref, pullOptions{verify: requireSigned})
	if err != nil {
		return "", "", fmt.Errorf("pull %s: %w", ref, err)
	}
	return res.Image.Name + ":" + res.Image.Tag, res.Image.DiskDigest, nil
}

// isEnforce reports whether --verify is enforce; checkImageFlags has
// already refused a value that does not parse.
func isEnforce(verify string) bool {
	p, err := signing.ParseVerifyPolicy(verify)
	return err == nil && p == signing.VerifyEnforce
}

// checkImageFlags checks --verify and --pull, which need nothing from the
// daemon to be refused.
func checkImageFlags(imageRef, verify, pull string) error {
	switch pull {
	case pullMissing, pullAlways, pullNever:
	default:
		return fmt.Errorf("--pull must be missing, always or never, not %q", pull)
	}
	policy, err := signing.ParseVerifyPolicy(verify)
	if err != nil {
		return err
	}
	if policy == signing.VerifyEnforce && imageRef == "" {
		return fmt.Errorf("verify: signature verification requires a name:tag image, not a file path")
	}
	return nil
}

// isMethodNotFound reports whether the daemon does not offer the call.
func isMethodNotFound(err error) bool {
	var rpc *api.RPCError
	return errors.As(err, &rpc) && rpc != nil && rpc.Code == -32601
}
