package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/imageconfig"
	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/netconst"
	pkg "github.com/AitorConS/jerboa/internal/package"
)

// BuildConfig holds the parameters for building a unikernel image.
type BuildConfig struct {
	Platform string
	Packages []pkg.Reference
	// Name is the image name (e.g. "hello").
	Name string
	// Tag is the image tag (default "latest" if empty).
	Tag string
	// BinaryPath is the path to the static ELF binary to package. May be empty
	// when BaseDir is set and ProgramPath names a program already inside BaseDir.
	BinaryPath string
	// BaseDir, when non-empty, is an extracted base image filesystem tree (such
	// as from Extract) copied into the image before PkgFiles are layered on top.
	// Regular files, permissions, directories, symbolic links and hard links are
	// preserved. Mutually exclusive with BaseTar.
	BaseDir string
	// BaseTar, when non-empty, is an exported base image POSIX tar archive (such
	// as from ExportTar / ExportTemp) merged with PkgFiles before running
	// `burrow mkfs --from-tar`. Preserves contents, exact POSIX modes, per-file
	// UID/GID owners, symbolic links, hard links and case-sensitive names on
	// Linux, macOS and Windows. Mutually exclusive with BaseDir.
	BaseTar string
	// BaseRef and BaseDigest record the parent image this build layered on top
	// of (from / --from). When BaseDigest is non-empty, Manifest.Base is populated.
	BaseRef    string
	BaseDigest string
	// ProgramPath, when non-empty, is the in-image guest path at which the
	// program is placed and from which it is executed (e.g.
	// "usr/local/postgresql/bin/postgres"). The program the image runs,
	// argv[0], and /proc/self/exe all resolve to this path, so binaries that
	// locate their installation prefix relative to their own executable (e.g.
	// postgres) and binaries with $ORIGIN-relative RPATHs resolve correctly.
	// Empty places the program flat at /program (the default for compiled and
	// interpreted-runtime builds, where the layout is irrelevant).
	ProgramPath string
	// Memory is the default VM memory string (e.g. "256M").
	Memory string
	// CPUs is the default number of virtual CPUs.
	CPUs int
	// PkgFiles is a list of package files to include in the image.
	// Each entry carries both the host path (on the build machine) and the
	// guest path (inside the image). For jerboa packages, GuestPath is
	// typically filepath.Base(HostPath). For ops packages, GuestPath
	// preserves the sysroot/ hierarchy (e.g. "lib/x86_64-linux-gnu/libc.so").
	PkgFiles []pkg.File
	// Entrypoint is the script or file to pass as the first argument to the
	// runtime binary (e.g. "hi.js" for Node.js). Empty for compiled languages.
	// Emitted with a leading "/" (image-root-relative).
	Entrypoint string
	// Args holds additional argv elements appended after Entrypoint (if set).
	// Used by lang="raw" builds to pass arguments to the resolved program
	// (e.g. ["-jar", "/app.jar"]). Each element is emitted as-is — use
	// absolute in-image paths for file arguments.
	Args []string
	// Process is the user, working directory and fork capability the
	// program runs with ([program] user, cwd and fork).
	Process Process
	// Env holds runtime environment variables to bake into the image manifest.
	// Sourced from ops package.manifest Env fields and language driver output.
	Env map[string]string
	// Port is the service port declared for the image. It is metadata only:
	// network config is injected at run time (fw_cfg / boot args), not baked
	// into the manifest.
	Port int
	// Ports holds default host:guest port-publish specs (from [run] ports).
	// Stored in the image manifest and applied at run time when the VM joins a
	// network and no -p flag is given.
	Ports []string
	// DiskSize is the minimum boot disk size (e.g. "512M", "1G"), leaving free
	// space for runtime writes. It is recorded as Config.MinDiskSize and
	// applied when a VM starts; the stored image is not padded with zeros.
	DiskSize string
	// Output is where burrow's output is written. Nil defaults to os.Stderr.
	Output io.Writer
	// Warn, when set, is told each warning the build has for whoever asked
	// for it: the system calls the program makes that the kernel does not
	// have.
	Warn func(string)
	// UUID is the root filesystem UUID (32 hex digits) given to burrow.
	// Build fills it from the image contents and process settings (see
	// ContentUUID), so identical inputs get the same UUID.
	UUID string
	// Created is the image creation time; zero means now. Builds pass the
	// time from SOURCE_DATE_EPOCH to make the manifest reproducible too.
	Created time.Time
	// BurrowRun runs the burrow tool that makes the image. Required.
	BurrowRun BurrowFunc
	// Templates are the configuration files a run renders from its
	// environment; nil for none (see internal/imageconfig).
	Templates *imageconfig.Spec
}

// Builder produces unikernel images from ELF binaries and stores them.
type Builder struct {
	store    *Store
	recorder Recorder
}

// NewBuilder returns a Builder that stores images in store.
func NewBuilder(store *Store) *Builder {
	return &Builder{store: store}
}

// WithRecorder returns the builder with r told about every build.
func (b *Builder) WithRecorder(r Recorder) *Builder {
	b.recorder = r
	return b
}

// BuildRecord describes a finished build to a Recorder. It is only valid
// during the Record call: the build's temporary inputs are removed after it.
type BuildRecord struct {
	// Manifest is the stored manifest, with its disk digest.
	Manifest Manifest
	// DiskPath is the stored disk, which a Recorder only reads.
	DiskPath string
}

// Recorder keeps a record of a build, such as its image recipe, and returns
// the digest to remember with the image tag.
type Recorder interface {
	Record(ctx context.Context, rec BuildRecord) (string, error)
}

// Build packages binaryPath into a disk image and registers it in the store.
func (b *Builder) Build(ctx context.Context, cfg BuildConfig) (Manifest, error) {
	if err := validateBuildConfig(cfg); err != nil {
		return Manifest{}, fmt.Errorf("build: %w", err)
	}
	if cfg.Tag == "" {
		cfg.Tag = "latest"
	}
	if cfg.Memory == "" {
		cfg.Memory = "256M"
	}
	if cfg.CPUs == 0 {
		cfg.CPUs = 1
	}
	if err := cfg.Process.Validate(); err != nil {
		return Manifest{}, fmt.Errorf("build: %w", err)
	}
	if cfg.Templates != nil {
		if err := cfg.Templates.Validate(); err != nil {
			return Manifest{}, fmt.Errorf("build: %w", err)
		}
	}
	// What a run would refuse is not stored: jerboa run checks the image's
	// defaults the same way.
	if err := ValidateRunConfig(Config{Memory: cfg.Memory, CPUs: cfg.CPUs}); err != nil {
		return Manifest{}, fmt.Errorf("build: %w", err)
	}
	minDisk, err := ParseDiskSize(cfg.DiskSize)
	if err != nil {
		return Manifest{}, fmt.Errorf("build: %w", err)
	}

	var platform string
	var baseTarIdx *TarIndex
	if cfg.BaseTar != "" {
		baseTarIdx, err = IndexTar(cfg.BaseTar)
		if err != nil {
			return Manifest{}, fmt.Errorf("build: %w", err)
		}
		overrideProgram := cfg.BinaryPath != ""
		if overrideProgram {
			if err := checkELF(cfg.BinaryPath); err != nil {
				return Manifest{}, fmt.Errorf("build: %w", err)
			}
		}
		platform, err = pkg.ValidateImageWithBaseTar(cfg.BinaryPath, cfg.ProgramPath, cfg.BaseTar, overrideProgram, cfg.PkgFiles, cfg.Platform)
		if err != nil {
			return Manifest{}, fmt.Errorf("build: %w", err)
		}
	} else {
		validationBinary := cfg.BinaryPath
		overrideProgram := true
		if validationBinary == "" && cfg.BaseDir != "" {
			resolvedHost, _, err := ResolveInRoot(cfg.BaseDir, "/"+programGuestPath(cfg))
			if err != nil {
				return Manifest{}, fmt.Errorf("build: base program /%s: %w", programGuestPath(cfg), err)
			}
			validationBinary = resolvedHost
			overrideProgram = false
		}
		if err := checkELF(validationBinary); err != nil {
			return Manifest{}, fmt.Errorf("build: %w", err)
		}
		platform, err = pkg.ValidateImageWithBase(validationBinary, cfg.ProgramPath, cfg.BaseDir, overrideProgram, cfg.PkgFiles, cfg.Platform)
		if err != nil {
			return Manifest{}, fmt.Errorf("build: %w", err)
		}
	}
	architecture := strings.TrimPrefix(platform, "linux/")
	if err := pkg.ValidateReferences(cfg.Packages, platform); err != nil {
		return Manifest{}, err
	}

	tmp, err := os.CreateTemp("", "jerboa-build-*.img")
	if err != nil {
		return Manifest{}, fmt.Errorf("build: create temp image: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		return Manifest{}, fmt.Errorf("build: close temp: %w", err)
	}
	defer func() { _ = os.Remove(tmpPath) }()

	// Bake /etc/resolv.conf so the guest's libc resolver points at the daemon's
	// guest DNS server, letting VMs resolve each other by name on their network.
	// Without this the guest has no nameserver and every lookup fails.
	// cleanup is always non-nil; defer it before the error check so a temp file
	// created just before a WriteString/Close failure is still removed.
	resolvCleanup, resolvErr := injectResolvConfWithBase(&cfg, baseTarIdx)
	defer resolvCleanup()
	if resolvErr != nil {
		return Manifest{}, fmt.Errorf("build: %w", resolvErr)
	}
	userCleanup, userErr := injectUserFilesWithBase(&cfg, baseTarIdx)
	defer userCleanup()
	if userErr != nil {
		return Manifest{}, fmt.Errorf("build: %w", userErr)
	}

	// Include daemon-injected files in the final path/collision check.
	validationProgram := cfg.ProgramPath
	if validationProgram == "" {
		validationProgram = "program"
	}
	finalFiles := append([]pkg.File{}, cfg.PkgFiles...)
	if cfg.BinaryPath != "" {
		finalFiles = append(finalFiles, pkg.File{HostPath: cfg.BinaryPath, GuestPath: validationProgram})
	}
	if len(finalFiles) > 0 {
		if err := pkg.ValidateFiles(finalFiles, platform); err != nil {
			return Manifest{}, err
		}
	}

	uuid, err := ContentUUID(cfg)
	if err != nil {
		return Manifest{}, fmt.Errorf("build: %w", err)
	}
	cfg.UUID = uuid
	if err := buildBurrow(ctx, cfg, tmpPath, minDisk); err != nil {
		return Manifest{}, fmt.Errorf("build: %w", err)
	}

	stat, err := os.Stat(tmpPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("build: stat image: %w", err)
	}

	var base *BaseImage
	if cfg.BaseDigest != "" {
		base = &BaseImage{
			Ref:        cfg.BaseRef,
			DiskDigest: cfg.BaseDigest,
		}
	}
	m := Manifest{
		SchemaVersion: SchemaKernel,
		Kernel:        KernelJerboa,
		Architecture:  architecture,
		Platform:      platform,
		Packages:      cfg.Packages,
		Base:          base,
		Name:          cfg.Name,
		Tag:           cfg.Tag,
		Created:       created(cfg.Created),
		Config: Config{
			Memory:      cfg.Memory,
			CPUs:        cfg.CPUs,
			Ports:       cfg.Ports,
			MinDiskSize: minDisk,
		},
		DiskSize: stat.Size(),
	}

	// PutMove hashes the image once and renames it into the store instead of
	// copying — the deferred os.Remove above becomes a no-op on success.
	m, err = b.store.PutMove(cfg.Name, cfg.Tag, m, tmpPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("build: store: %w", err)
	}
	// The image is recorded as its disk (a disk recipe), so it can be pushed.
	if b.recorder != nil {
		m = b.record(ctx, m)
	}
	return m, nil
}

// record stores the build's recipe. The image itself is already built and
// stored, so a failure only means it cannot be pushed until it is rebuilt.
func (b *Builder) record(ctx context.Context, m Manifest) Manifest {
	disk, err := b.store.DiskPath(m.Ref())
	if err != nil {
		slog.Warn("build: image recipe not recorded; the image cannot be pushed", "image", m.Ref(), "err", err)
		return m
	}
	digest, err := b.recorder.Record(ctx, BuildRecord{
		Manifest: m,
		DiskPath: disk,
	})
	if err != nil {
		slog.Warn("build: image recipe not recorded; the image cannot be pushed", "image", m.Ref(), "err", err)
		return m
	}
	if err := b.store.SetRecipe(m.Ref(), digest); err != nil {
		slog.Warn("build: image recipe not linked to its tag", "image", m.Ref(), "err", err)
		return m
	}
	m.Recipe = digest
	return m
}

// resolvConf is the /etc/resolv.conf baked into every image. It is the same on
// every build host so images are reproducible and portable: Linux and macOS
// networks serve DNS at netconst.DNSAnycastIP, and macOS user-mode (slirp)
// networking answers there too from VMM releases that alias it. 10.0.2.3 is
// the fallback for older VMMs, whose slirp DNS only answers at that address.
var resolvConf = "nameserver " + netconst.DNSAnycastIP + "\nnameserver 10.0.2.3\noptions timeout:1\n"

// injectResolvConf writes a temporary /etc/resolv.conf pointing at the daemon's
// guest DNS server and appends it to cfg.PkgFiles so the build bakes it into
// the image. It returns a cleanup func (always non-nil) to remove the temp file.
// If a package already ships /etc/resolv.conf it is left untouched.
func injectResolvConf(cfg *BuildConfig) (cleanup func(), err error) {
	return injectResolvConfWithBase(cfg, nil)
}

func injectResolvConfWithBase(cfg *BuildConfig, baseTarIdx *TarIndex) (cleanup func(), err error) {
	return injectFile(cfg, baseTarIdx, "etc/resolv.conf", resolvConf)
}

// passwd and group are the /etc/passwd and /etc/group baked into an image
// whose packages ship none. They name root alone, as the /etc/passwd ops
// writes into every image does: programs look their user up (Go's
// os/user, getpwuid for the home directory, thttpd -u root, dolt, influxdb,
// wasmer) and stop when the lookup fails. The kernel itself reads neither.
// %s is root's home directory (see defaultHome).
const (
	passwdFormat = "root:x:0:0:root:%s:/bin/nobash\n" //nolint:gosec // G101: a passwd entry with no password ("x"), not a credential
	group        = "root:x:0:\n"
)

// homeDir is root's home in passwd, and HOME for a program run as root,
// unless the image's files say otherwise (see defaultHome).
const homeDir = "/root"

// maxPasswdSize bounds how much of a package's /etc/passwd is read: it comes
// from outside, and a passwd that names a home directory is a few lines.
const maxPasswdSize = 1 << 20

// injectUserFiles adds passwd and group to cfg when no package ships them,
// and HOME (unless something set it) and, for a program that runs as root,
// the home directory itself. HOME is, in order: what the package manifest,
// the build or unikernel.toml set; the home of the program's user in the
// /etc/passwd a package ships; for root, the one directory under /home the
// packages ship (eyberg/opencloud keeps its configuration in /home/eyberg),
// else /root. A program run as another user with no passwd entry gets none.
// It returns a cleanup func (always non-nil).
func injectUserFiles(cfg *BuildConfig) (cleanup func(), err error) {
	return injectUserFilesWithBase(cfg, nil)
}

func injectUserFilesWithBase(cfg *BuildConfig, baseTarIdx *TarIndex) (cleanup func(), err error) {
	uid := processUID(cfg.Process)
	shipped, hasPasswd := guestFile(cfg.PkgFiles, "etc/passwd")
	home := ""
	switch {
	case hasPasswd:
		home = passwdHome(shipped.HostPath, uid)
	case baseTarIdx != nil:
		if data, err := baseTarIdx.ReadFile("/etc/passwd", maxPasswdSize); err == nil {
			home = passwdHomeBytes(data, uid)
		}
	case cfg.BaseDir != "":
		if host, _, err := ResolveInRoot(cfg.BaseDir, "/etc/passwd"); err == nil {
			if info, statErr := os.Lstat(host); statErr == nil && info.Mode().IsRegular() {
				home = passwdHome(host, uid)
			}
		}
	}
	if home == "" && uid == 0 {
		home = defaultHomeForBuild(cfg, baseTarIdx)
	}

	rmPasswd, err := injectFile(cfg, baseTarIdx, "etc/passwd", fmt.Sprintf(passwdFormat, defaultHomeForBuild(cfg, baseTarIdx)))
	if err != nil {
		return rmPasswd, err
	}
	rmGroup, err := injectFile(cfg, baseTarIdx, "etc/group", group)
	cleanup = func() { rmPasswd(); rmGroup() }
	if err != nil {
		return cleanup, err
	}
	if _, ok := cfg.Env["HOME"]; !ok && home != "" {
		env := make(map[string]string, len(cfg.Env)+1)
		for k, v := range cfg.Env {
			env[k] = v
		}
		env["HOME"] = home
		cfg.Env = env
	}
	if !runsAsRoot(cfg.Process) {
		return cleanup, nil
	}
	if h := cfg.Env["HOME"]; h == home && h != "" && h != "/" && !hasGuestPathInBuild(cfg, baseTarIdx, strings.TrimPrefix(h, "/")) {
		cfg.PkgFiles = append(cfg.PkgFiles, pkg.File{GuestPath: strings.TrimPrefix(h, "/"), IsDir: true})
	}
	return cleanup, nil
}

func defaultHomeForBuild(cfg *BuildConfig, baseTarIdx *TarIndex) string {
	if h := defaultHome(cfg.PkgFiles); h != homeDir {
		return h
	}
	if baseTarIdx != nil {
		return baseTarIdx.DefaultHome()
	}
	if cfg.BaseDir == "" {
		return homeDir
	}
	hostHome, _, err := ResolveInRoot(cfg.BaseDir, "/home")
	if err != nil {
		return homeDir
	}
	entries, err := os.ReadDir(hostHome)
	if err != nil {
		return homeDir
	}
	var only string
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		if only != "" && only != de.Name() {
			return homeDir
		}
		only = de.Name()
	}
	if only == "" {
		return homeDir
	}
	return "/home/" + only
}

func hasGuestPathInBuild(cfg *BuildConfig, baseTarIdx *TarIndex, guest string) bool {
	if hasGuestPath(cfg.PkgFiles, guest) {
		return true
	}
	if baseTarIdx != nil && baseTarIdx.Has(guest) {
		return true
	}
	return hasBaseEntry(cfg.BaseDir, guest)
}

func hasBaseEntry(baseDir, guest string) bool {
	if baseDir == "" {
		return false
	}
	_, _, err := resolveInRoot(baseDir, "/"+strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(guest)), "/"), false)
	return err == nil
}

// defaultHome is root's home when no package ships /etc/passwd: the one
// directory the image's files put under /home, as packages built for a
// user keep their state there (/home/eyberg in eyberg/opencloud), or
// /root when there is none or more than one.
func defaultHome(files []pkg.File) string {
	var only string
	for _, f := range files {
		gp := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(f.GuestPath)), "/")
		rest, ok := strings.CutPrefix(gp, "home/")
		if !ok {
			continue
		}
		name, below, nested := strings.Cut(rest, "/")
		if name == "" || (!nested && !f.IsDir) || (nested && below == "") {
			continue // a file directly in /home names no home directory
		}
		if only != "" && only != name {
			return homeDir
		}
		only = name
	}
	if only == "" {
		return homeDir
	}
	return "/home/" + only
}

// guestFile returns the file files put at guest.
func guestFile(files []pkg.File, guest string) (pkg.File, bool) {
	for _, f := range files {
		if !f.IsDir && strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(f.GuestPath)), "/") == guest {
			return f, true
		}
	}
	return pkg.File{}, false
}

// passwdHome returns the home directory of uid in the passwd file at host,
// or "" when the file cannot be read, has no entry for uid, or names a home
// that is not a clean absolute path. It reads at most maxPasswdSize bytes
// and only a regular file.
func passwdHome(host string, uid uint64) string {
	info, err := os.Lstat(host)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(host) //nolint:gosec // G304: a package file the build already lists
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }() // read-only: a close error loses nothing
	data, err := io.ReadAll(io.LimitReader(f, maxPasswdSize))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) < 7 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		n, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil || n != uid {
			continue
		}
		home := fields[5]
		if !strings.HasPrefix(home, "/") || path.Clean(home) != home {
			return ""
		}
		return home
	}
	return ""
}

// processUID is the user ID p runs the program as. Process.Validate has
// checked User is numeric; anything else counts as root, as runsAsRoot does.
func processUID(p Process) uint64 {
	uid, _, _ := strings.Cut(p.User, ":")
	n, err := strconv.ParseUint(uid, 10, 32)
	if err != nil {
		return 0
	}
	return n
}

// runsAsRoot reports whether p runs the program with user ID 0.
func runsAsRoot(p Process) bool {
	uid, _, _ := strings.Cut(p.User, ":")
	return p.User == "" || strings.TrimLeft(uid, "0") == ""
}

// hasGuestPath reports whether files place anything at guest, or below it.
func hasGuestPath(files []pkg.File, guest string) bool {
	for _, f := range files {
		gp := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(f.GuestPath)), "/")
		if gp == guest || strings.HasPrefix(gp, guest+"/") {
			return true
		}
	}
	return false
}

// injectFile writes content to a temporary file and appends it to
// cfg.PkgFiles at guest, unless a file is already there. It returns a cleanup
// func (always non-nil) to remove the temporary file.
func injectFile(cfg *BuildConfig, baseTarIdx *TarIndex, guest, content string) (cleanup func(), err error) {
	cleanup = func() {}
	for _, f := range cfg.PkgFiles {
		if strings.TrimPrefix(filepath.ToSlash(f.GuestPath), "/") == guest {
			return cleanup, nil
		}
	}
	if baseTarIdx != nil && baseTarIdx.Has(guest) {
		return cleanup, nil
	}
	if hasBaseEntry(cfg.BaseDir, guest) {
		return cleanup, nil
	}
	tmp, err := os.CreateTemp("", "jerboa-"+path.Base(guest)+"-*")
	if err != nil {
		return cleanup, fmt.Errorf("create %s: %w", guest, err)
	}
	tmpPath := tmp.Name()
	cleanup = func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return cleanup, fmt.Errorf("write %s: %w", guest, err)
	}
	if err := tmp.Close(); err != nil {
		return cleanup, fmt.Errorf("close %s: %w", guest, err)
	}
	cfg.PkgFiles = append(cfg.PkgFiles, pkg.File{HostPath: tmpPath, GuestPath: guest})
	return cleanup, nil
}

func validateBuildConfig(cfg BuildConfig) error {
	if cfg.Name == "" {
		return fmt.Errorf("name is required")
	}
	if err := naming.ValidateLocalImageName(cfg.Name, cfg.Tag); err != nil {
		return err
	}
	if cfg.BaseDir != "" && cfg.BaseTar != "" {
		return fmt.Errorf("base dir and base tar cannot be used together")
	}
	if cfg.BinaryPath == "" && ((cfg.BaseDir == "" && cfg.BaseTar == "") || cfg.ProgramPath == "") {
		return fmt.Errorf("binary path is required")
	}
	if cfg.BurrowRun == nil {
		return fmt.Errorf("an image needs the burrow tool")
	}
	return nil
}

func checkELF(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open binary %s: %w", path, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			_ = err // best effort
		}
	}()
	magic := make([]byte, 4)
	if _, err := f.Read(magic); err != nil {
		return fmt.Errorf("read binary %s: %w", path, err)
	}
	if magic[0] != 0x7f || magic[1] != 'E' || magic[2] != 'L' || magic[3] != 'F' {
		return fmt.Errorf("%s is not an ELF binary", path)
	}
	return nil
}

// ContentUUID derives the image's filesystem UUID from what the image holds:
// its content description (buildManifest) with every host path replaced by
// the SHA-256 of that file's contents, and its [program] process settings.
// Host paths are temporary build-context locations and never enter it, so the
// same program, files, arguments, environment and process settings give the
// same UUID on any machine. The UUID is one of burrow's inputs, so a fixed one
// is what lets identical inputs give an identical disk; it does not by itself
// make the disk byte-identical.
func ContentUUID(cfg BuildConfig) (string, error) {
	cfg.UUID = ""
	digests := make(map[string]string)
	var firstErr error
	var text string
	if cfg.BaseTar != "" {
		baseEntries, err := SnapshotTar(cfg.BaseTar)
		if err != nil {
			return "", fmt.Errorf("content uuid: %w", err)
		}
		var b strings.Builder
		b.WriteString("base-tar\n")
		for _, e := range baseEntries {
			fmt.Fprintf(&b, "%s %04o %d:%d %s %s %s\n", e.Kind, e.Mode, e.UID, e.GID, quoteManifestString(e.Path), e.SHA256, quoteManifestString(e.LinkTarget))
		}
		text = b.String()
	} else if cfg.BaseDir != "" {
		baseEntries, err := SnapshotTree(cfg.BaseDir)
		if err != nil {
			return "", fmt.Errorf("content uuid: %w", err)
		}
		var b strings.Builder
		b.WriteString("base\n")
		for _, e := range baseEntries {
			fmt.Fprintf(&b, "%s %04o %s %s %s\n", e.Kind, e.Mode, quoteManifestString(e.Path), e.SHA256, quoteManifestString(e.LinkTarget))
		}
		text = b.String()
	}
	text += buildManifest(cfg, func(host string) string {
		if host == "" {
			return ""
		}
		if d, ok := digests[host]; ok {
			return d
		}
		// Shares the digest cache that package and collision checks fill, so
		// a build hashes each file once.
		d, err := pkg.FileDigest(host)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("content uuid: %w", err)
		}
		digests[host] = d
		return d
	})
	if firstErr != nil {
		return "", firstErr
	}
	// The user, working directory and fork capability are written into the
	// disk by burrow too: two images that differ only there are different
	// disks. Without them the text is what it was before they existed, so
	// an image that sets none keeps its UUID.
	if args := cfg.Process.burrowArgs(); len(args) > 0 {
		text += "\nprocess " + strings.Join(args, " ")
	}
	// The templates move files and add the spec to the disk.
	if cfg.Templates != nil {
		spec, err := cfg.Templates.Marshal()
		if err != nil {
			return "", fmt.Errorf("content uuid: %w", err)
		}
		text += "\ntemplates " + string(spec)
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16]), nil
}

// created returns t in UTC, or the current time when t is zero.
func created(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

// buildManifest renders what the image holds as a tuple document, the
// manifest format of the C kernel's mkfs, kept so that ContentUUID, its only
// reader, gives the UUIDs of earlier builds; hostRef maps each absolute host
// path to the value written for it.
func buildManifest(cfg BuildConfig, hostRef func(string) string) string {
	absBin, _ := filepath.Abs(cfg.BinaryPath)

	// progGuest is the slash-separated, root-relative path at which the program
	// lives in the image. Default "program" (→ /program). A ProgramPath override
	// runs the binary from its real package location so self-locating programs
	// and $ORIGIN-relative RPATHs resolve.
	progGuest := programGuestPath(cfg)
	progRef := "/" + progGuest

	root := newManifestNode()

	for _, f := range cfg.PkgFiles {
		guestPath := f.GuestPath
		if guestPath == "" {
			guestPath = filepath.Base(f.HostPath)
		}
		if f.IsDir {
			insertManifestDir(root, filepath.ToSlash(guestPath))
		} else {
			abs, _ := filepath.Abs(f.HostPath)
			insertManifestFile(root, filepath.ToSlash(guestPath), abs)
		}
	}

	// Place the program node last so it is authoritative when ProgramPath
	// coincides with a package file already present at that path (the raw/ops
	// case, where the same binary is also streamed among the package files).
	if cfg.BinaryPath != "" {
		insertManifestFile(root, progGuest, absBin)
	}

	var b strings.Builder
	b.WriteString("(\n    children:(\n")
	writeManifestChildren(&b, root, "        ", hostRef)
	fmt.Fprintf(&b, "    )\n    program:%s\n", manifestValue(progRef))
	var argv []string
	if cfg.Entrypoint != "" {
		argv = append(argv, "/"+filepath.ToSlash(cfg.Entrypoint))
	}
	argv = append(argv, cfg.Args...)
	if len(argv) > 0 {
		fmt.Fprintf(&b, "    arguments:(0:%s", manifestValue(progRef))
		for i, a := range argv {
			fmt.Fprintf(&b, " %d:%s", i+1, manifestValue(a))
		}
		b.WriteString(")\n")
	}
	b.WriteString("    environment:(")
	if len(cfg.Env) > 0 {
		keys := make([]string, 0, len(cfg.Env))
		for k := range cfg.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(manifestName(k))
			b.WriteByte(':')
			b.WriteString(manifestValue(cfg.Env[k]))
			b.WriteByte(' ')
		}
	}
	b.WriteString(")\n")
	if cfg.UUID != "" {
		fmt.Fprintf(&b, "    uuid:%s\n", cfg.UUID)
	}
	b.WriteString(")")
	return b.String()
}

// manifestNode is a node in the manifest's file tree.
type manifestNode struct {
	hostPath string
	children map[string]*manifestNode
}

func newManifestNode() *manifestNode {
	return &manifestNode{children: make(map[string]*manifestNode)}
}

// insertManifestFile inserts a file at the given slash-separated guest path.
func insertManifestFile(node *manifestNode, guestPath, hostPath string) {
	parts := strings.FieldsFunc(guestPath, func(r rune) bool { return r == '/' })
	cur := node
	for i, part := range parts {
		if i == len(parts)-1 {
			cur.children[part] = &manifestNode{hostPath: hostPath}
		} else {
			if cur.children[part] == nil {
				cur.children[part] = newManifestNode()
			}
			cur = cur.children[part]
		}
	}
}

// insertManifestDir ensures a directory node exists at the given slash-separated
// guest path. Called for empty directories from package sysroots so the manifest
// names them even when they contain no files.
func insertManifestDir(node *manifestNode, guestPath string) {
	parts := strings.FieldsFunc(guestPath, func(r rune) bool { return r == '/' })
	cur := node
	for _, part := range parts {
		if cur.children[part] == nil {
			cur.children[part] = newManifestNode()
		}
		cur = cur.children[part]
	}
}

// manifestNameTerminals are the characters the tuple parser treats as
// name terminators (whitespace, parens, brackets, colons, pipes). Package
// trees can contain filenames with such characters (e.g. "Lorem ipsum.txt",
// "script (dev).tmpl"), which would otherwise truncate the parsed name and
// derail the parser — so those names must be quoted.
const manifestNameTerminals = " \t\n\r()[]:|/\"\\"

// manifestName returns name formatted for use as a manifest tuple key, quoting
// it when it contains characters the tuple parser would treat as terminators.
// The parser's quoted-string reader only recognizes "\" as an escape for the
// following literal character, so only '"' and '\' need escaping.
func manifestName(name string) string {
	if !strings.ContainsAny(name, manifestNameTerminals) {
		return name
	}
	return quoteManifestString(name)
}

// manifestValueTerminals are value terminators in the tuple parser.
// Values have a smaller terminal set than names: only whitespace and parens/brackets.
// Unlike names, values may contain ':', '/', '|' unquoted.
const manifestValueTerminals = " \t\n\r()[]"

// quoteManifestString always quotes s, escaping quotes and backslashes, so no
// file name can end the string early and add keys of its own.
func quoteManifestString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// manifestValue returns v formatted for use as a manifest tuple value, quoting
// it when it contains characters the tuple parser would treat as terminators.
func manifestValue(v string) string {
	if v != "" && !strings.ContainsAny(v, manifestValueTerminals+"\"\\") {
		return v
	}
	return quoteManifestString(v)
}

// writeManifestChildren serializes the children of node into b at the given indent level.
// Directory nodes wrap their entries in a nested children:(...) scope — the manifest
// parser only descends into a directory when it finds a children: key inside the node.
func writeManifestChildren(b *strings.Builder, node *manifestNode, indent string, hostRef func(string) string) {
	keys := make([]string, 0, len(node.children))
	for k := range node.children {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		child := node.children[key]
		b.WriteString(indent)
		b.WriteString(manifestName(key))
		b.WriteString(":")
		if child.hostPath != "" {
			// Quoted: host paths can contain spaces or parens (e.g. extracted
			// package files like "Lorem ipsum.txt" or "script (dev).tmpl"),
			// which the tuple parser would otherwise treat as value terminators.
			b.WriteString(`(contents:(host:`)
			b.WriteString(quoteManifestString(filepath.ToSlash(hostRef(child.hostPath))))
			b.WriteString(`))` + "\n")
		} else {
			inner := indent + "    "
			b.WriteString("(\n")
			b.WriteString(inner)
			b.WriteString("children:(\n")
			writeManifestChildren(b, child, inner+"    ", hostRef)
			b.WriteString(inner)
			b.WriteString(")\n")
			b.WriteString(indent)
			b.WriteString(")\n")
		}
	}
}

// ParseDiskSize parses a disk size the way mkfs does: an integer (decimal, or
// 0x hexadecimal) optionally followed by k, m or g (any case, binary units)
// and an optional "B" or "iB". An empty string is zero.
func ParseDiskSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, nil
	}
	i := 0
	if strings.HasPrefix(t, "0x") || strings.HasPrefix(t, "0X") {
		i = 2
		for i < len(t) && strings.ContainsRune("0123456789abcdefABCDEF", rune(t[i])) {
			i++
		}
	} else {
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
		}
	}
	n, err := strconv.ParseInt(t[:i], 0, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid disk size %q", s)
	}
	unit := strings.ToLower(t[i:])
	unit = strings.TrimSuffix(strings.TrimSuffix(unit, "ib"), "b")
	mul := map[string]int64{"": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30}[unit]
	if mul == 0 || n > math.MaxInt64/mul {
		return 0, fmt.Errorf("invalid disk size %q", s)
	}
	return n * mul, nil
}
