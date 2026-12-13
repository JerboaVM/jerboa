package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

// loadOpsPackageEnvs reads the Env field from each ops package's package.manifest
// and returns a merged map. Errors are silently skipped — missing or malformed
// manifests must not block the build.
func loadOpsPackageEnvs(pkgRefs []string, archs ...string) map[string]string {
	opsStore, err := openOpsStore(optionalPackageArch(archs))
	if err != nil {
		return nil
	}

	manifest, err := opsStore.FetchManifestCached()
	if err != nil {
		return nil
	}

	env := make(map[string]string)
	for _, ref := range pkgRefs {
		id, parseErr := pkg.ParseOpsIdentifier(ref)
		if parseErr != nil {
			continue
		}
		target := manifest.LookupArch(id.Namespace, id.Name, id.Version, optionalPackageArch(archs))
		if target == nil {
			continue
		}
		cfg, loadErr := opsStore.LoadPackageManifest(target.Namespace, target.Name, target.Version)
		if loadErr != nil {
			continue
		}
		for k, v := range cfg.Env {
			env[k] = v
		}
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

// mergePkgRefs concatenates package refs from unikernel.toml and --pkg flags,
// dropping exact duplicates while preserving order (toml refs first).
func mergePkgRefs(fromConfig, fromFlags []string) []string {
	seen := make(map[string]bool, len(fromConfig)+len(fromFlags))
	var out []string
	for _, ref := range append(append([]string{}, fromConfig...), fromFlags...) {
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

// opsProgram is how an ops package's package.manifest says it is started.
type opsProgram struct {
	// Path names the file to execute, for findProgramBinary.
	Path string
	// Argv0 is Args[0] of the manifest, which ops passes as argv[0].
	Argv0 string
	// Args are the arguments after argv[0].
	Args []string
}

// loadOpsProgramDefaults reads Program/Args from each ops package's
// package.manifest and returns the first declared program, read the way ops
// reads it (lepton BuildPackageManifest and the pkg flags): Program is the
// file the kernel executes, an absolute path inside sysroot/ or
// "<name>_<version>/<binary>" for the binary at the package top, and Args is
// the whole argv, Args[0] included. Args[0] is argv[0], which the program does
// not read as an argument, so the image runs Program with Args[1:]. Args[0] is
// often not a path into the package at all ("java" for
// /usr/lib/jvm/jdk-20.0.1/bin/java, or a first real argument such as "-b" that
// ops drops the same way), so it names the program only when the manifest has
// no Program; opsProgramFile decides whether to run the program from it.
// This lets a raw build run an ops package with no [program] section in
// unikernel.toml: the package already declares how it is meant to be started.
// Errors are silently skipped — a missing or malformed manifest simply yields
// no default, and the caller reports the actionable error.
func loadOpsProgramDefaults(pkgRefs []string, archs ...string) opsProgram {
	opsStore, err := openOpsStore(optionalPackageArch(archs))
	if err != nil {
		return opsProgram{}
	}
	manifest, err := opsStore.FetchManifestCached()
	if err != nil {
		return opsProgram{}
	}
	for _, ref := range pkgRefs {
		id, parseErr := pkg.ParseOpsIdentifier(ref)
		if parseErr != nil {
			continue
		}
		target := manifest.LookupArch(id.Namespace, id.Name, id.Version, optionalPackageArch(archs))
		if target == nil {
			continue
		}
		cfg, loadErr := opsStore.LoadPackageManifest(target.Namespace, target.Name, target.Version)
		if loadErr != nil {
			continue
		}
		if prog := opsProgramOf(cfg); prog.Path != "" {
			return prog
		}
	}
	return opsProgram{}
}

// opsProgramOf reads the program out of one package.manifest.
func opsProgramOf(cfg *pkg.OpsPackageManifestConfig) opsProgram {
	var prog opsProgram
	if len(cfg.Args) > 0 {
		prog.Argv0 = cfg.Args[0]
		prog.Args = cfg.Args[1:]
	}
	switch {
	case strings.HasPrefix(cfg.Program, "/"):
		prog.Path = cfg.Program
	case cfg.Program != "":
		// "pkg_version/binary": ops puts the binary at the package top
		// at /<binary>, which is where findProgramBinary finds it.
		prog.Path = filepath.Base(cfg.Program)
	default:
		prog.Path = prog.Argv0
	}
	return prog
}

// opsProgramFile finds the file an ops package runs: Program, or the file at
// argv0 when argv0 is an absolute path to a copy of it. The Rust kernel
// starts a program with argv[0] set to the path it runs it from, while ops
// runs Program with Args[0] as argv[0]; a program that finds its
// installation from argv[0], as postgres does, therefore needs to run from
// argv0 (eyberg/postgresql: Program postgresql_11.3.0/postgres, Args[0]
// /usr/local/pgsql/bin/postgres, the same binary). Anything else at argv0 (a
// launcher script, another binary) is not what ops runs, and Program is used.
func opsProgramFile(pkgFiles []pkg.File, prog opsProgram) (hostPath, guestPath string, err error) {
	hostPath, guestPath, err = findProgramBinary(pkgFiles, prog.Path)
	if err != nil || !strings.HasPrefix(prog.Argv0, "/") {
		return hostPath, guestPath, err
	}
	want := strings.TrimPrefix(prog.Argv0, "/")
	for _, f := range pkgFiles {
		if f.IsDir || strings.TrimPrefix(filepath.ToSlash(f.GuestPath), "/") != want {
			continue
		}
		if same, cmpErr := sameContent(hostPath, f.HostPath); cmpErr == nil && same {
			return f.HostPath, filepath.ToSlash(f.GuestPath), nil
		}
		break
	}
	return hostPath, guestPath, nil
}

// sameContent reports whether the files at a and b hold the same bytes.
func sameContent(a, b string) (bool, error) {
	ia, err := os.Stat(a)
	if err != nil {
		return false, fmt.Errorf("compare %s: %w", a, err)
	}
	ib, err := os.Stat(b)
	if err != nil {
		return false, fmt.Errorf("compare %s: %w", b, err)
	}
	if os.SameFile(ia, ib) {
		return true, nil
	}
	if ia.Size() != ib.Size() {
		return false, nil
	}
	da, err := fileSHA256(a)
	if err != nil {
		return false, err
	}
	db, err := fileSHA256(b)
	if err != nil {
		return false, err
	}
	return da == db, nil
}

func fileSHA256(p string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(p) //nolint:gosec // a file of the extracted package store
	if err != nil {
		return sum, fmt.Errorf("hash %s: %w", p, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, fmt.Errorf("hash %s: %w", p, err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// resolvePackages downloads and extracts packages, returning the list of
// package files that should be included in the manifest.
func resolvePackages(ctx context.Context, pkgRefs []string) ([]pkg.File, error) { //nolint:unparam // ctx reserved for future cancellation
	store, err := pkg.NewStore(pkgStorePath())
	if err != nil {
		return nil, err
	}
	var files []pkg.File
	for _, ref := range pkgRefs {
		name, version := parsePkgRef(ref)
		resolved, identity, err := store.Resolve(name, version, "linux/"+packageArchFor(ctx))
		if err != nil {
			return nil, err
		}
		for i := range resolved {
			r := identity
			resolved[i].Reference = &r
		}
		files = append(files, resolved...)
	}
	return files, nil
}

// resolveOpsPackages downloads and extracts ops packages, returning the list
// of package files with proper guest paths (preserving sysroot/ hierarchy).
func resolveOpsPackages(ctx context.Context, pkgRefs []string) ([]pkg.File, error) { //nolint:unparam // ctx reserved for future cancellation
	opsStore, err := openOpsStore(packageArchFor(ctx))
	if err != nil {
		return nil, fmt.Errorf("open ops package store: %w", err)
	}

	manifest, err := opsStore.FetchManifestCached()
	if err != nil {
		return nil, fmt.Errorf("fetch ops manifest: %w", err)
	}

	var files []pkg.File
	for _, ref := range pkgRefs {
		id, err := pkg.ParseOpsIdentifier(ref)
		if err != nil {
			return nil, fmt.Errorf("parse ops package %q: %w", ref, err)
		}

		target := manifest.LookupArch(id.Namespace, id.Name, id.Version, packageArchFor(ctx))
		if target == nil {
			return nil, fmt.Errorf("ops package %q not found in manifest", ref)
		}

		if !opsStore.IsDownloaded(target.Namespace, target.Name, target.Version) {
			if err := opsStore.Download(target.Namespace, target.Name, target.Version, target.SHA256); err != nil {
				return nil, fmt.Errorf("download ops package %s: %w", target.Name, err)
			}
		}
		if !opsStore.IsExtracted(target.Namespace, target.Name, target.Version) {
			if err := opsStore.Extract(target.Namespace, target.Name, target.Version); err != nil {
				return nil, fmt.Errorf("extract ops package %s: %w", target.Name, err)
			}
		}

		pkgFiles, ref, err := opsStore.VerifiedFiles(target.Namespace, target.Name, target.Version, "linux/"+packageArchFor(ctx), target.SHA256)
		if err != nil {
			return nil, fmt.Errorf("ops package %s: %w", target.Name, err)
		}
		for i := range pkgFiles {
			pkgFiles[i].Reference = &ref
		}
		files = append(files, pkgFiles...)
	}
	return files, nil
}

// filterCoveredAutoPkgs removes auto-packages whose base name is already
// covered by a user-provided package, so the driver doesn't double-resolve.
// Uses prefix matching so "python3" (user) covers "python" (auto) and vice versa.
func filterCoveredAutoPkgs(autoPkgs, userPkgs []string) []string {
	if len(userPkgs) == 0 {
		return autoPkgs
	}
	userBaseNames := make([]string, 0, len(userPkgs))
	for _, ref := range userPkgs {
		name, _ := parsePkgRef(ref)
		if idx := strings.LastIndex(name, "/"); idx >= 0 {
			name = name[idx+1:]
		}
		userBaseNames = append(userBaseNames, name)
	}
	filtered := autoPkgs[:0:0]
	for _, ref := range autoPkgs {
		autoName, _ := parsePkgRef(ref)
		if idx := strings.LastIndex(autoName, "/"); idx >= 0 {
			autoName = autoName[idx+1:]
		}
		covered := false
		for _, userName := range userBaseNames {
			if sameRuntimeFamily(userName, autoName) {
				covered = true
				break
			}
		}
		if !covered {
			filtered = append(filtered, ref)
		}
	}
	return filtered
}

// sameRuntimeFamily reports whether two runtime base names refer to the same
// runtime, allowing only a trailing numeric version to differ (python/python3,
// node/node20). It does not treat arbitrary shared prefixes as equivalent, so
// "node-exporter" does not cover "node".
func sameRuntimeFamily(a, b string) bool {
	if a == b {
		return true
	}
	long, short := a, b
	if len(b) > len(a) {
		long, short = b, a
	}
	if !strings.HasPrefix(long, short) {
		return false
	}
	rest := long[len(short):]
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return rest != ""
}

// resolveAutoPackages resolves language runtime packages (e.g. "node:20")
// and returns the list of extracted package files.
func resolveAutoPackages(ctx context.Context, autoPkgs []string, pkgSource string) ([]pkg.File, error) {
	if len(autoPkgs) == 0 {
		return nil, nil
	}

	if pkgSource == "ops" {
		return resolveOpsAutoPackages(ctx, autoPkgs)
	}

	return resolvePackages(ctx, autoPkgs)
}

// opsRuntimeNamespace is the ops namespace bare runtime names (node:20,
// python:3.12) resolve in.
const opsRuntimeNamespace = "eyberg"

func lookupOpsPackage(manifest *pkg.OpsPackageList, name, version string, archs ...string) *pkg.OpsPackage {
	// Build a list of name aliases to try: the ops ecosystem names the Python
	// runtime "python3" rather than "python", so try both.
	names := []string{name}
	switch name {
	case "python":
		names = append(names, "python3", "python2")
	case "python3":
		names = append(names, "python")
	case "python2":
		names = append(names, "python")
	}

	// A bare name resolves only in the primary namespace. Falling through
	// to others let gaps there (a version or an architecture eyberg lacks)
	// decide whose runtime went into the image; another namespace's package
	// is used only when named, e.g. --pkg nanovms/node:20.
	for _, alias := range names {
		if t := manifest.LookupArch(opsRuntimeNamespace, alias, version, optionalPackageArch(archs)); t != nil {
			return t
		}
	}
	// LookupArch already matches version prefixes ("20" → 20.x) and returns
	// the highest match, so nothing is left to search.
	return nil
}

func resolveOpsAutoPackages(ctx context.Context, autoPkgs []string) ([]pkg.File, error) { //nolint:unparam // ctx reserved for future cancellation
	opsStore, err := openOpsStore(packageArchFor(ctx))
	if err != nil {
		return nil, fmt.Errorf("open ops package store: %w", err)
	}

	manifest, err := opsStore.FetchManifestCached()
	if err != nil {
		return nil, fmt.Errorf("fetch ops manifest: %w", err)
	}

	var files []pkg.File
	for _, ref := range autoPkgs {
		pkgName, pkgVer := parsePkgRef(ref)

		var target *pkg.OpsPackage
		if strings.Contains(pkgName, "/") {
			id, parseErr := pkg.ParseOpsIdentifier(pkgName)
			if parseErr != nil {
				return nil, fmt.Errorf("parse ops package %q: %w", pkgName, parseErr)
			}
			if pkgVer != "" && pkgVer != "latest" {
				id.Version = pkgVer
			}
			target = manifest.LookupArch(id.Namespace, id.Name, id.Version, packageArchFor(ctx))
		} else {
			target = lookupOpsPackage(manifest, pkgName, pkgVer, packageArchFor(ctx))
		}
		if target == nil {
			if !strings.Contains(pkgName, "/") {
				return nil, fmt.Errorf("ops package %q not found in the %s namespace of the manifest for linux/%s; to use another publisher's runtime, name it with --pkg <namespace>/%s", ref, opsRuntimeNamespace, packageArchFor(ctx), ref)
			}
			return nil, fmt.Errorf("ops package %q not found in manifest", ref)
		}

		if !opsStore.IsDownloaded(target.Namespace, target.Name, target.Version) {
			if err := opsStore.Download(target.Namespace, target.Name, target.Version, target.SHA256); err != nil {
				return nil, fmt.Errorf("download ops package %s: %w", target.Name, err)
			}
		}
		if !opsStore.IsExtracted(target.Namespace, target.Name, target.Version) {
			if err := opsStore.Extract(target.Namespace, target.Name, target.Version); err != nil {
				return nil, fmt.Errorf("extract ops package %s: %w", target.Name, err)
			}
		}

		pkgFiles, ref, err := opsStore.VerifiedFiles(target.Namespace, target.Name, target.Version, "linux/"+packageArchFor(ctx), target.SHA256)
		if err != nil {
			return nil, fmt.Errorf("ops package %s: %w", target.Name, err)
		}
		for i := range pkgFiles {
			pkgFiles[i].Reference = &ref
		}
		files = append(files, pkgFiles...)
	}
	return files, nil
}

// The target travels with a build context, without mutating process environment.
type packagePlatformKey struct{}

func packageArchFor(ctx context.Context) string {
	if arch, ok := ctx.Value(packagePlatformKey{}).(string); ok {
		return arch
	}
	return pkg.ArchSlug()
}
func optionalPackageArch(archs []string) string {
	if len(archs) > 0 {
		return archs[0]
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
