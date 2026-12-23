package builder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Lang represents a programming language supported by the build system.
type Lang int

const (
	// LangUnknown indicates the language could not be determined.
	LangUnknown Lang = iota
	// LangGo indicates a Go project.
	LangGo
	// LangNode indicates a Node.js project.
	LangNode
	// LangPython indicates a Python project.
	LangPython
	// LangRust indicates a Rust project.
	LangRust
	// LangRaw indicates a generic, driver-agnostic build (see RawDriver).
	LangRaw
)

// String returns the human-readable name of the language.
func (l Lang) String() string {
	switch l {
	case LangGo:
		return "go"
	case LangNode:
		return "node"
	case LangPython:
		return "python"
	case LangRust:
		return "rust"
	case LangRaw:
		return "raw"
	default:
		return "unknown"
	}
}

// ParseLang parses a language string (case-insensitive) into a Lang.
func ParseLang(s string) (Lang, error) {
	switch strings.ToLower(s) {
	case "go":
		return LangGo, nil
	case "node", "nodejs":
		return LangNode, nil
	case "python", "py":
		return LangPython, nil
	case "rust":
		return LangRust, nil
	case "raw":
		return LangRaw, nil
	default:
		return LangUnknown, fmt.Errorf("unsupported language %q: use go, node, python, rust, or raw", s)
	}
}

// BuildResult holds the output of a successful language build.
type BuildResult struct {
	// BinaryPath is the path to the compiled ELF binary.
	// For interpreted languages (Node, Python), this may be empty and
	// SourceDir should be used instead.
	BinaryPath string
	// SourceDir is the directory containing the application source files
	// to include in the image (used for interpreted languages).
	SourceDir string
	// Entrypoint is the command or script that should be used as the program entrypoint.
	Entrypoint string
	// Packages lists language runtime packages that should be included in the image
	// (e.g. "node:20" for Node.js projects).
	Packages []string
	// Env holds runtime environment variables required by this build (e.g. PYTHONPATH
	// when pip installed packages into a non-default directory).
	Env map[string]string
}

// Driver is the interface that each language builder must implement.
type Driver interface {
	// Detect checks whether the given directory contains a project of this language.
	// Returns true if the language markers are found.
	Detect(dir string) bool

	// Build compiles the project in dir and returns the path to the resulting binary.
	Build(ctx context.Context, dir string, opts Options) (BuildResult, error)

	// Lang returns the language this driver builds.
	Lang() Lang
}

// Options contains language-independent build options passed to every driver.
type Options struct {
	// Entrypoint overrides the default entrypoint for the language (e.g. "cmd/server/main.go" for Go).
	Entrypoint string
	// BuildArgs are extra arguments passed to the language build tool.
	BuildArgs []string
	// Env is additional environment variables for the build process.
	Env []string
	// PkgFiles are pre-resolved package file paths to include in the image.
	PkgFiles []string
	// Platform is the target platform for cross-compilation. Defaults to the current platform.
	Platform Platform
	// Output is where subprocess output (compiler, package manager, etc.) is written.
	// If nil, defaults to os.Stderr.
	Output io.Writer
	// InstallScripts lets the Node package manager run the install scripts of dependencies.
	InstallScripts bool
	// PackageManager overrides Node.js package manager detection ("npm", "pnpm", "yarn", or "bun").
	PackageManager string
	// Sandbox confines the language tools, whose build scripts run project
	// and dependency code. They keep network access to fetch dependencies.
	Sandbox Sandbox
}

// buildOutput returns the writer for subprocess output, falling back to os.Stderr.
func (o Options) buildOutput() io.Writer {
	if o.Output != nil {
		return o.Output
	}
	return os.Stderr
}

// DetectLanguage inspects dir and returns the language detected.
// If multiple markers exist and langHint is non-zero, langHint takes precedence.
// Returns LangUnknown and an error if detection is ambiguous and no hint is given.
func DetectLanguage(dir string, langHint Lang) (Lang, error) {
	if langHint != LangUnknown {
		return langHint, nil
	}

	var detected []Lang
	drivers := AvailableDrivers()
	for _, d := range drivers {
		if d.Detect(dir) {
			detected = append(detected, d.Lang())
		}
	}

	switch len(detected) {
	case 0:
		return LangUnknown, fmt.Errorf("no language detected in %s: specify --lang explicitly", dir)
	case 1:
		return detected[0], nil
	default:
		names := make([]string, len(detected))
		for i, l := range detected {
			names[i] = l.String()
		}
		return LangUnknown, fmt.Errorf("ambiguous language detected (%s): specify --lang explicitly", strings.Join(names, ", "))
	}
}

// GetDriver returns the Driver for the given language, or an error if unavailable.
func GetDriver(lang Lang) (Driver, error) {
	for _, d := range AvailableDrivers() {
		if d.Lang() == lang {
			return d, nil
		}
	}
	return nil, fmt.Errorf("no build driver for language %q", lang)
}

// AvailableDrivers returns all registered build drivers.
func AvailableDrivers() []Driver {
	return []Driver{
		&GoDriver{},
		&NodeDriver{},
		&PythonDriver{},
		&RustDriver{},
		&RawDriver{},
	}
}

// RawDriver is a language-agnostic build mode for runtimes without a
// dedicated driver (Java, .NET, Ruby, PHP, ...). It performs no compilation
// itself — [build] run handles build steps, and [program] in unikernel.toml
// names the runtime binary (resolved from --pkg files) and its arguments.
// Never auto-detected; opt-in via lang = "raw".
type RawDriver struct{}

// Lang returns LangRaw.
func (r *RawDriver) Lang() Lang { return LangRaw }

// Detect always returns false — raw mode is opt-in only.
func (r *RawDriver) Detect(dir string) bool { return false }

// Build returns dir as the source directory, deferring all program/argument
// resolution to the caller's [program] handling.
func (r *RawDriver) Build(ctx context.Context, dir string, opts Options) (BuildResult, error) {
	return BuildResult{SourceDir: dir}, nil
}

// NodeDriver builds Node.js projects into unikernel images.
type NodeDriver struct{}

// Lang returns LangNode.
func (n *NodeDriver) Lang() Lang { return LangNode }

// Detect checks for package.json in dir.
func (n *NodeDriver) Detect(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "package.json"))
	return err == nil
}

// ParseNodePackageManager validates a Node.js package manager name.
// Empty string means auto-detect.
func ParseNodePackageManager(s string) (string, error) {
	pm := strings.ToLower(strings.TrimSpace(s))
	switch pm {
	case "", "npm", "pnpm", "yarn", "bun":
		return pm, nil
	default:
		return "", fmt.Errorf("unsupported Node package manager %q: use npm, pnpm, yarn, or bun", s)
	}
}

// builderLookPath is exec.LookPath, replaceable in unit tests.
var builderLookPath = exec.LookPath

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// resolveNodePackageManager picks the Node.js package manager for dir.
// Priority: explicit override > package.json "packageManager" field >
// lockfiles in dir > first available manager in PATH (npm, pnpm, yarn, bun).
func resolveNodePackageManager(dir, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return ParseNodePackageManager(override)
	}

	if data, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		var pkg struct {
			PackageManager string `json:"packageManager"`
		}
		if json.Unmarshal(data, &pkg) == nil && strings.TrimSpace(pkg.PackageManager) != "" {
			name, _, _ := strings.Cut(strings.TrimSpace(pkg.PackageManager), "@")
			if pm, err := ParseNodePackageManager(name); err == nil && pm != "" {
				return pm, nil
			}
		}
	}

	lockfiles := []struct {
		file string
		pm   string
	}{
		{"pnpm-lock.yaml", "pnpm"},
		{"yarn.lock", "yarn"},
		{"bun.lock", "bun"},
		{"bun.lockb", "bun"},
		{"package-lock.json", "npm"},
		{"npm-shrinkwrap.json", "npm"},
	}
	for _, lf := range lockfiles {
		if fileExists(filepath.Join(dir, lf.file)) {
			return lf.pm, nil
		}
	}

	for _, candidate := range []string{"npm", "pnpm", "yarn", "bun"} {
		if _, err := builderLookPath(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no Node package manager found in PATH (tried npm, pnpm, yarn, bun); install one or set --package-manager / [build] package_manager")
}

// yarnMajorVersion runs `yarn --version` inside sb and returns its major
// version number. A failed probe returns an error rather than silently
// falling back to Classic flags against a Yarn Berry project.
func yarnMajorVersion(ctx context.Context, dir string, sb Sandbox) (int, error) {
	// Network: true matches the install step so a Corepack yarn shim can
	// download a pinned packageManager version on first run.
	cmd, done, err := sb.Command(ctx, Step{Dir: dir, Network: true}, "yarn", "--version")
	if err != nil {
		return 0, fmt.Errorf("detect yarn version: %w", err)
	}
	out, err := cmd.Output()
	done()
	if err != nil {
		return 0, fmt.Errorf("detect yarn version: %w", err)
	}
	ver := strings.TrimSpace(string(out))
	majorStr, _, _ := strings.Cut(ver, ".")
	major, err := strconv.Atoi(majorStr)
	if err != nil || major < 1 {
		return 0, fmt.Errorf("detect yarn version: unexpected output %q", ver)
	}
	return major, nil
}

// yarnHasWorkspaceTools reports whether .yarnrc.yml declares the Yarn 2/3
// workspace-tools plugin that provides `yarn workspaces focus`.
func yarnHasWorkspaceTools(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, ".yarnrc.yml")) //nolint:gosec // project config
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "workspace-tools")
}

// nodeInstallCommand returns the executable, arguments, and extra environment
// variables to install production dependencies with pm in dir.
func nodeInstallCommand(ctx context.Context, dir, pm string, installScripts bool, sb Sandbox) (string, []string, []string, error) {
	switch pm {
	case "pnpm":
		// --config.node-linker=hoisted produces a flat node_modules layout
		// without symlinks into a virtual store, which packages cleanly into
		// the guest image.
		args := []string{"install", "--prod", "--config.node-linker=hoisted"}
		if fileExists(filepath.Join(dir, "pnpm-lock.yaml")) {
			args = append(args, "--frozen-lockfile")
		}
		if !installScripts {
			args = append(args, "--ignore-scripts")
		}
		return "pnpm", args, []string{"pnpm_config_update_notifier=false"}, nil
	case "yarn":
		major, err := yarnMajorVersion(ctx, dir, sb)
		if err != nil {
			return "", nil, nil, err
		}
		if major >= 2 {
			extra := []string{"YARN_NODE_LINKER=node-modules"}
			if fileExists(filepath.Join(dir, "yarn.lock")) {
				extra = append(extra, "YARN_ENABLE_IMMUTABLE_INSTALLS=true")
			}
			if !installScripts {
				extra = append(extra, "YARN_ENABLE_SCRIPTS=false")
			}
			// `yarn workspaces focus --production` is built in from Yarn 4
			// and provided by the workspace-tools plugin in Yarn 2/3. Plain
			// `yarn install` in Berry installs devDependencies too, so fail
			// with an actionable message rather than shipping them in the image.
			if major >= 4 || yarnHasWorkspaceTools(dir) {
				return "yarn", []string{"workspaces", "focus", "--production"}, extra, nil
			}
			return "", nil, nil, fmt.Errorf("yarn v%d requires the workspace-tools plugin to install production-only dependencies (run 'yarn plugin import workspace-tools' or upgrade to Yarn 4)", major)
		}
		args := []string{"install", "--production"}
		if fileExists(filepath.Join(dir, "yarn.lock")) {
			args = append(args, "--frozen-lockfile")
		}
		if !installScripts {
			args = append(args, "--ignore-scripts")
		}
		return "yarn", args, nil, nil
	case "bun":
		args := []string{"install", "--production"}
		if fileExists(filepath.Join(dir, "bun.lock")) || fileExists(filepath.Join(dir, "bun.lockb")) {
			args = append(args, "--frozen-lockfile")
		}
		if !installScripts {
			args = append(args, "--ignore-scripts")
		}
		return "bun", args, nil, nil
	default: // npm
		// npm ci is faster and reproducible when a lockfile exists; --omit=dev
		// replaces the deprecated --production. --no-audit/--no-fund skip
		// network round-trips that only produce advisory output.
		sub := "install"
		if fileExists(filepath.Join(dir, "package-lock.json")) {
			sub = "ci"
		}
		args := []string{sub, "--omit=dev", "--no-audit", "--no-fund"}
		if !installScripts {
			// Dependencies' install scripts run arbitrary code on the build
			// machine; [build] install_scripts = true opts back in.
			args = append(args, "--ignore-scripts")
		}
		return "npm", args, nil, nil
	}
}

// Build installs dependencies (when package.json is present) using the selected
// or detected Node.js package manager (npm, pnpm, yarn, or bun) and returns the
// source directory with the node entrypoint.
func (n *NodeDriver) Build(ctx context.Context, dir string, opts Options) (BuildResult, error) {
	entrypoint, err := nodeEntrypoint(dir, opts.Entrypoint)
	if err != nil {
		return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
	}

	nodeVersion, err := nodeVersionFromPackageJSON(dir)
	if err != nil {
		return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
	}

	_, pkgJSONErr := os.Stat(filepath.Join(dir, "package.json"))
	if pkgJSONErr != nil && !os.IsNotExist(pkgJSONErr) {
		return BuildResult{}, fmt.Errorf("build dependencies: %w", pkgJSONErr)
	}
	if pkgJSONErr == nil {
		pm, err := resolveNodePackageManager(dir, opts.PackageManager)
		if err != nil {
			return BuildResult{}, fmt.Errorf("node driver: %w", err)
		}
		nodeHash := sha256.New()
		_, _ = nodeHash.Write([]byte(pm + "\n" + nodeVersion + "\n" + runtime.GOOS + "/" + runtime.GOARCH + "\n" + strconv.FormatBool(opts.InstallScripts)))
		for _, name := range []string{
			"package.json", "package-lock.json", "npm-shrinkwrap.json", ".npmrc",
			"pnpm-lock.yaml", "pnpm-workspace.yaml",
			"yarn.lock", ".yarnrc.yml",
			"bun.lock", "bun.lockb",
		} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil && !os.IsNotExist(err) {
				return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
			}
			_, _ = nodeHash.Write([]byte(name))
			_, _ = nodeHash.Write(data)
		}
		stampPath := filepath.Join(dir, "node_modules", ".jerboa-deps-stamp")
		stamp := hex.EncodeToString(nodeHash.Sum(nil))
		if readStamp(stampPath) != stamp {
			bin, args, extraEnv, err := nodeInstallCommand(ctx, dir, pm, opts.InstallScripts, opts.Sandbox)
			if err != nil {
				return BuildResult{}, fmt.Errorf("node driver: %w", err)
			}
			step := Step{Dir: dir, Network: true}
			if len(extraEnv) > 0 {
				step.Env = Env(extraEnv...)
			}
			installCmd, done, err := opts.Sandbox.Command(ctx, step, bin, args...)
			if err != nil {
				return BuildResult{}, fmt.Errorf("node driver: %w", err)
			}
			w := opts.buildOutput()
			installCmd.Stdout = w
			installCmd.Stderr = w
			err = installCmd.Run()
			done()
			if err != nil {
				return BuildResult{}, fmt.Errorf("node driver: %s install: %w", pm, err)
			}
			if err := os.MkdirAll(filepath.Dir(stampPath), 0o755); err != nil {
				return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
			}
			if err := writeStamp(stampPath, stamp); err != nil {
				return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
			}
		}
	}

	pkgRef := "node:" + nodeVersion
	return BuildResult{
		SourceDir:  dir,
		Entrypoint: entrypoint,
		Packages:   []string{pkgRef},
	}, nil
}

// readStamp returns the dependency stamp at path, or "" when there is none
// or the entry is not a regular file (a build step may have left a link
// there).
func readStamp(path string) string {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	data, err := os.ReadFile(path) //nolint:gosec // the project's own stamp
	if err != nil {
		return ""
	}
	return string(data)
}

// writeStamp records a dependency stamp at path without following links.
// Confined build steps write to the directory the stamp lives in, and the
// stamp is written from outside the sandbox, so a link the steps left at
// path, or in place of its directory, must not send the write elsewhere:
// the directory must be a real one, and the stamp goes to a new file in it
// that is then renamed over whatever entry is at path.
func writeStamp(path, stamp string) error {
	dir := filepath.Dir(path)
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("write deps stamp: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("write deps stamp: %s is not a directory", dir)
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("write deps stamp: %w", err)
	}
	tmp := f.Name()
	_, err = f.WriteString(stamp)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644) //nolint:gosec // a stamp, like the rest of the project
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write deps stamp: %w", err)
	}
	return nil
}

// nodeEntrypoint determines the entrypoint script for the Node.js project.
// Priority: opts override > package.json "main" field > "index.js" default.
func nodeEntrypoint(dir string, override string) (string, error) {
	if override != "" {
		if _, err := os.Stat(filepath.Join(dir, override)); err != nil {
			return "", fmt.Errorf("node driver: entrypoint %s not found: %w", override, err)
		}
		return override, nil
	}

	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return "index.js", nil //nolint:nilerr // missing file → use default entrypoint
	}

	var pkg struct {
		Main string `json:"main"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "index.js", nil //nolint:nilerr // malformed file → use default entrypoint
	}
	if pkg.Main != "" {
		return pkg.Main, nil
	}
	return "index.js", nil
}

var (
	nodeClauseRE = regexp.MustCompile(`^(>=|<=|!=|==|[<>^~=])?\s*v?(\d+)(?:\.(\d+|x|\*))?(?:\.(\d+|x|\*))?$`)
	pyClauseRE   = regexp.MustCompile(`^(>=|<=|!=|==|~=|[<>])\s*(\d+)(?:\.(\d+))?(?:\.(\d+|\*))?$`)
	pyBareRE     = regexp.MustCompile(`^(\d+)\.(\d+)(?:\.\d+)?$`)
)

// Published official base image tags, ordered from lowest to highest.
// DefaultBaseImage picks the default tag when it satisfies the project's
// version constraint, otherwise the lowest published tag that satisfies it,
// falling back to the default when a broad/legacy constraint (e.g. ">=3.8" or
// ">=18 <22") matches no older tag or cannot be parsed.
var (
	publishedNodeMajors = []int{22, 24}
	defaultNodeMajor    = 22
	publishedPythonVers = [][2]int{{3, 12}, {3, 13}, {3, 14}}
	defaultPythonVer    = [2]int{3, 12}
)

// DefaultBaseImage returns the default official base image for interpreted
// languages when unikernel.toml and --from omit one. Go, Rust and raw builds
// have no default base image.
func DefaultBaseImage(lang Lang, dir string) (string, error) {
	switch lang {
	case LangNode:
		v, err := nodeVersionFromPackageJSON(dir)
		if err != nil {
			return "", err
		}
		return "jerboa/node:" + v, nil
	case LangPython:
		v, err := pythonVersionFromConfig(dir)
		if err != nil {
			return "", err
		}
		return "jerboa/python:" + v, nil
	default:
		return "", nil
	}
}

func selectNodeVersion(spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "*" {
		return strconv.Itoa(defaultNodeMajor)
	}
	branches := strings.Split(spec, "||")
	matchesBranch := func(cand int, branch string) bool {
		tokens := strings.Fields(strings.ReplaceAll(branch, ",", " "))
		if len(tokens) == 0 {
			return false
		}
		for _, tok := range tokens {
			m := nodeClauseRE.FindStringSubmatch(tok)
			if m == nil {
				return false
			}
			op := m[1]
			val, err := strconv.Atoi(m[2])
			if err != nil {
				return false
			}
			switch op {
			case "", "=", "==", "^", "~":
				if cand != val {
					return false
				}
			case ">=":
				if cand < val {
					return false
				}
			case ">":
				if cand <= val {
					return false
				}
			case "<=":
				if cand > val {
					return false
				}
			case "<":
				if cand >= val {
					return false
				}
			case "!=":
				if cand == val {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	matchesAny := func(cand int) bool {
		for _, b := range branches {
			if matchesBranch(cand, b) {
				return true
			}
		}
		return false
	}
	if matchesAny(defaultNodeMajor) {
		return strconv.Itoa(defaultNodeMajor)
	}
	for _, cand := range publishedNodeMajors {
		if matchesAny(cand) {
			return strconv.Itoa(cand)
		}
	}
	return strconv.Itoa(defaultNodeMajor)
}

func cmpPyVer(a, b [2]int) int {
	if a[0] != b[0] {
		if a[0] < b[0] {
			return -1
		}
		return 1
	}
	if a[1] < b[1] {
		return -1
	}
	if a[1] > b[1] {
		return 1
	}
	return 0
}

func selectPythonVersion(spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return fmt.Sprintf("%d.%d", defaultPythonVer[0], defaultPythonVer[1])
	}
	if m := pyBareRE.FindStringSubmatch(spec); m != nil {
		maj, err1 := strconv.Atoi(m[1])
		min, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil {
			for _, cand := range publishedPythonVers {
				if cand == [2]int{maj, min} {
					return fmt.Sprintf("%d.%d", cand[0], cand[1])
				}
			}
		}
		return fmt.Sprintf("%d.%d", defaultPythonVer[0], defaultPythonVer[1])
	}
	clauses := strings.Split(spec, ",")
	matchesAll := func(cand [2]int) bool {
		parsed := 0
		for _, raw := range clauses {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			m := pyClauseRE.FindStringSubmatch(raw)
			if m == nil {
				return false
			}
			parsed++
			op := m[1]
			maj, err := strconv.Atoi(m[2])
			if err != nil {
				return false
			}
			hasMinor := m[3] != ""
			min := 0
			if hasMinor {
				min, err = strconv.Atoi(m[3])
				if err != nil {
					return false
				}
			}
			hasPatch := m[4] != "" && m[4] != "*"
			target := [2]int{maj, min}
			cmp := cmpPyVer(cand, target)
			switch op {
			case "==", "~=":
				if hasMinor {
					if cand != target {
						return false
					}
				} else if cand[0] != maj {
					return false
				}
			case ">=":
				if cmp < 0 {
					return false
				}
			case ">":
				if hasPatch {
					if cmp < 0 {
						return false
					}
				} else if cmp <= 0 {
					return false
				}
			case "<=":
				if cmp > 0 {
					return false
				}
			case "<":
				if hasPatch {
					if cmp > 0 {
						return false
					}
				} else if cmp >= 0 {
					return false
				}
			case "!=":
				if hasMinor && !hasPatch && cand == target {
					return false
				}
			default:
				return false
			}
		}
		return parsed > 0
	}
	if matchesAll(defaultPythonVer) {
		return fmt.Sprintf("%d.%d", defaultPythonVer[0], defaultPythonVer[1])
	}
	for _, cand := range publishedPythonVers {
		if matchesAll(cand) {
			return fmt.Sprintf("%d.%d", cand[0], cand[1])
		}
	}
	return fmt.Sprintf("%d.%d", defaultPythonVer[0], defaultPythonVer[1])
}

// nodeVersionFromPackageJSON reads the "engines.node" field from package.json
// and picks a published Node major tag that satisfies the constraint.
// Defaults to "22" if not specified, unparseable, or unsatisfied by published tags.
func nodeVersionFromPackageJSON(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("read runtime configuration: %w", err)
		}
		return "22", nil // missing file → use default node version
	}

	var pkg struct {
		Engines struct {
			Node string `json:"node"`
		} `json:"engines"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "22", nil //nolint:nilerr // malformed file → use default node version
	}
	return selectNodeVersion(pkg.Engines.Node), nil
}

// PythonDriver builds Python projects into unikernel images.
type PythonDriver struct{}

// Lang returns LangPython.
func (p *PythonDriver) Lang() Lang { return LangPython }

// Detect checks for pyproject.toml or requirements.txt in dir.
func (p *PythonDriver) Detect(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "requirements.txt")); err == nil {
		return true
	}
	return false
}

// resolvePipCommand locates a working pip executable in PATH, preferring pip,
// then pip3 (standard on Homebrew macOS and Debian/Ubuntu), then `python3 -m pip`
// or `python -m pip` (common on Windows) after probing `-m pip --version` inside
// sb so a Python installation lacking the pip module still gets an actionable error.
func resolvePipCommand(ctx context.Context, dir string, sb Sandbox, logOut io.Writer) (string, []string, error) {
	if _, err := builderLookPath("pip"); err == nil {
		return "pip", nil, nil
	}
	if _, err := builderLookPath("pip3"); err == nil {
		return "pip3", nil, nil
	}
	for _, py := range []string{"python3", "python"} {
		if _, err := builderLookPath(py); err != nil {
			continue
		}
		probe, done, err := sb.Command(ctx, Step{Dir: dir, Network: false}, py, "-m", "pip", "--version")
		if err != nil {
			return "", nil, fmt.Errorf("probe %s -m pip: %w", py, err)
		}
		if logOut != nil {
			probe.Stderr = logOut
		}
		err = probe.Run()
		done()
		if err == nil {
			return py, []string{"-m", "pip"}, nil
		}
		if ctx.Err() != nil {
			return "", nil, fmt.Errorf("probe %s -m pip: %w", py, ctx.Err())
		}
	}
	return "", nil, fmt.Errorf("no pip found in PATH (tried pip, pip3, python3 -m pip, python -m pip); install pip to build requirements.txt")
}

// Build installs Python dependencies and returns the source directory with
// the python runtime package. The result includes Packages=["python:3.12"]
// so the caller can resolve the Python runtime.
func (p *PythonDriver) Build(ctx context.Context, dir string, opts Options) (BuildResult, error) {
	entrypoint, err := pythonEntrypoint(dir, opts.Entrypoint)
	if err != nil {
		return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
	}

	pythonVersion, err := pythonVersionFromConfig(dir)
	if err != nil {
		return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
	}

	var env map[string]string
	if reqData, err := os.ReadFile(filepath.Join(dir, "requirements.txt")); err == nil {
		// Skip pip entirely when packages/ was already populated for the same
		// requirements.txt and python version — pip resolution dominates
		// rebuild time for unchanged projects. The stamp records a hash of
		// both; any change invalidates it and triggers a full reinstall.
		stampPath := filepath.Join(dir, "packages", ".jerboa-deps-stamp")
		wheelPlatform := "manylinux_2_17_x86_64"
		arch := opts.Platform.Arch
		if arch == "" {
			arch = runtime.GOARCH
		}
		if arch == "arm64" {
			wheelPlatform = "manylinux_2_17_aarch64"
		}
		sum := sha256.Sum256(append([]byte(pythonVersion+"\n"+wheelPlatform+"\n"), reqData...))
		stamp := hex.EncodeToString(sum[:])
		if strings.TrimSpace(readStamp(stampPath)) != stamp {
			pipBin, pipPrefix, err := resolvePipCommand(ctx, dir, opts.Sandbox, opts.buildOutput())
			if err != nil {
				return BuildResult{}, fmt.Errorf("python driver: %w", err)
			}
			// Download wheels for the Linux guest architecture.
			// The unikernel needs manylinux wheels, not
			// Windows or macOS ones. --only-binary :all: prevents pip from falling
			// back to source distributions that would compile for the host.
			// ABI tag: "3.12" → "cp312", "3.9" → "cp39", etc.
			staging, err := os.MkdirTemp(dir, ".python-packages-*")
			if err != nil {
				return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
			}
			staging, err = filepath.Abs(staging)
			if err != nil {
				return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
			}
			defer func() { _ = os.RemoveAll(staging) }()
			abiTag := "cp" + strings.ReplaceAll(pythonVersion, ".", "")
			pipArgs := append(make([]string, 0, len(pipPrefix)+13), pipPrefix...)
			pipArgs = append(pipArgs,
				"install",
				"-r", "requirements.txt",
				"--target", staging,
				"--upgrade",
				"--platform", wheelPlatform,
				"--python-version", pythonVersion,
				"--implementation", "cp",
				"--abi", abiTag,
				"--only-binary", ":all:",
			)
			pipCmd, done, err := opts.Sandbox.Command(ctx, Step{Dir: dir, Network: true}, pipBin, pipArgs...)
			if err != nil {
				return BuildResult{}, fmt.Errorf("python driver: %w", err)
			}
			w := opts.buildOutput()
			pipCmd.Stdout = w
			pipCmd.Stderr = w
			err = pipCmd.Run()
			done()
			if err != nil {
				return BuildResult{}, fmt.Errorf("python driver: pip install: %w", err)
			}
			packages := filepath.Join(dir, "packages")
			backup := packages + ".previous"
			if _, err := os.Stat(backup); err == nil {
				return BuildResult{}, fmt.Errorf("python dependency recovery needed: %s", backup)
			}
			hadPrevious := false
			if _, err := os.Stat(packages); err == nil {
				if err := os.Rename(packages, backup); err != nil {
					return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
				}
				hadPrevious = true
			}
			if err := os.Rename(staging, packages); err != nil {
				if hadPrevious {
					_ = os.Rename(backup, packages)
				}
				return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
			}
			if hadPrevious {
				if err := os.RemoveAll(backup); err != nil {
					return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
				}
			}
			if err := writeStamp(stampPath, stamp+"\n"); err != nil {
				return BuildResult{}, fmt.Errorf("python driver: %w", err)
			}
		}
		// pip installs to packages/; Python's default sys.path doesn't include it
		env = map[string]string{"PYTHONPATH": "/packages"}
	}

	pkgRef := "python:" + pythonVersion
	return BuildResult{
		SourceDir:  dir,
		Entrypoint: entrypoint,
		Packages:   []string{pkgRef},
		Env:        env,
	}, nil
}

// pythonEntrypoint determines the entrypoint script for the Python project.
// Priority: opts override > pyproject.toml [project] scripts > "main.py" default.
func pythonEntrypoint(dir string, override string) (string, error) {
	if override != "" {
		if _, err := os.Stat(filepath.Join(dir, override)); err != nil {
			return "", fmt.Errorf("python driver: entrypoint %s not found: %w", override, err)
		}
		return override, nil
	}

	data, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	if err != nil {
		return "main.py", nil //nolint:nilerr // missing file → use default entrypoint
	}

	var cfg struct {
		Project struct {
			Scripts map[string]string `toml:"scripts"`
		} `toml:"project"`
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return "main.py", nil //nolint:nilerr // malformed file → use default entrypoint
	}
	if len(cfg.Project.Scripts) > 0 {
		for _, script := range cfg.Project.Scripts {
			return script, nil
		}
	}
	return "main.py", nil
}

// pythonVersionFromConfig reads requires-python from pyproject.toml
// and returns the major.minor version. Defaults to "3.12" if not specified.
func pythonVersionFromConfig(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("read runtime configuration: %w", err)
		}
		return "3.12", nil // missing file → use default python version
	}

	var cfg struct {
		Project struct {
			RequiresPython string `toml:"requires-python"`
		} `toml:"project"`
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return "3.12", nil //nolint:nilerr // malformed file → use default python version
	}
	if cfg.Project.RequiresPython == "" {
		return "3.12", nil
	}

	return selectPythonVersion(cfg.Project.RequiresPython), nil
}

// rustStripConfigured reports whether the project already chooses how release
// builds are stripped: through CARGO_PROFILE_RELEASE_STRIP, or a strip key in
// [profile.release] of Cargo.toml or .cargo/config.toml. The environment
// variable would override either file, so the driver only sets it otherwise.
func rustStripConfigured(dir string) bool {
	if _, ok := os.LookupEnv("CARGO_PROFILE_RELEASE_STRIP"); ok {
		return true
	}
	for _, name := range []string{"Cargo.toml", filepath.Join(".cargo", "config.toml"), filepath.Join(".cargo", "config")} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var manifest struct {
			Profile struct {
				Release map[string]any `toml:"release"`
			} `toml:"profile"`
		}
		if toml.Unmarshal(data, &manifest) != nil {
			continue
		}
		if _, ok := manifest.Profile.Release["strip"]; ok {
			return true
		}
	}
	return false
}

// RustDriver builds Rust projects into static ELF binaries via cross-compilation.
type RustDriver struct{}

// Lang returns LangRust.
func (r *RustDriver) Lang() Lang { return LangRust }

// Detect checks for Cargo.toml in dir.
func (r *RustDriver) Detect(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "Cargo.toml"))
	return err == nil
}

// rustHostGOOS, rustHostGOARCH, and rustcToolchainInfo are replaceable in unit tests.
var (
	rustHostGOOS       = runtime.GOOS
	rustHostGOARCH     = runtime.GOARCH
	rustcToolchainInfo = queryRustcToolchainInfo
)

func queryRustcToolchainInfo(ctx context.Context, dir string, sb Sandbox) (sysroot, hostTriple string, ok bool) {
	srCmd, srDone, err := sb.Command(ctx, Step{Dir: dir, Network: false}, "rustc", "--print", "sysroot")
	if err != nil {
		return "", "", false
	}
	srOut, err := srCmd.Output()
	srDone()
	if err != nil {
		return "", "", false
	}
	sysroot = strings.TrimSpace(string(srOut))
	if sysroot == "" {
		return "", "", false
	}
	vvCmd, vvDone, err := sb.Command(ctx, Step{Dir: dir, Network: false}, "rustc", "-vV")
	if err != nil {
		return sysroot, "", false
	}
	vvOut, err := vvCmd.Output()
	vvDone()
	if err != nil {
		return sysroot, "", false
	}
	for _, line := range strings.Split(string(vvOut), "\n") {
		if h, found := strings.CutPrefix(strings.TrimSpace(line), "host:"); found {
			hostTriple = strings.TrimSpace(h)
			break
		}
	}
	return sysroot, hostTriple, hostTriple != ""
}

func cargoConfigPaths(dir string) []string {
	paths := []string{
		filepath.Join(dir, ".cargo", "config.toml"),
		filepath.Join(dir, ".cargo", "config"),
	}
	cargoHome := os.Getenv("CARGO_HOME")
	if cargoHome == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cargoHome = filepath.Join(home, ".cargo")
		}
	}
	if cargoHome != "" {
		paths = append(paths, filepath.Join(cargoHome, "config.toml"), filepath.Join(cargoHome, "config"))
	}
	return paths
}

func parseCargoRustflags(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		var parts []string
		for _, elem := range x {
			if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// rustLLDFlagsEnv returns the single Cargo rustflags environment assignment
// that Cargo will actually read (matching Cargo's real precedence:
// CARGO_ENCODED_RUSTFLAGS > RUSTFLAGS > CARGO_TARGET_<T>_RUSTFLAGS >
// target.<triple>.rustflags > CARGO_BUILD_RUSTFLAGS > build.rustflags), with
// the rust-lld linker flavor and crt-static flags appended.
func rustLLDFlagsEnv(dir, target, rfKey string) string {
	if v, ok := os.LookupEnv("CARGO_ENCODED_RUSTFLAGS"); ok && strings.TrimSpace(v) != "" {
		elems := strings.Split(v, "\x1f")
		if !strings.Contains(v, "linker-flavor=") {
			elems = append(elems, "-C", "linker-flavor=ld.lld")
		}
		if !strings.Contains(v, "crt-static") {
			elems = append(elems, "-C", "target-feature=+crt-static")
		}
		return "CARGO_ENCODED_RUSTFLAGS=" + strings.Join(elems, "\x1f")
	}
	appendSpaceFlags := func(base string) string {
		var parts []string
		if base = strings.TrimSpace(base); base != "" {
			parts = append(parts, base)
		}
		if !strings.Contains(base, "linker-flavor=") {
			parts = append(parts, "-C linker-flavor=ld.lld")
		}
		if !strings.Contains(base, "crt-static") {
			parts = append(parts, "-C target-feature=+crt-static")
		}
		return strings.Join(parts, " ")
	}
	if v, ok := os.LookupEnv("RUSTFLAGS"); ok && strings.TrimSpace(v) != "" {
		return "RUSTFLAGS=" + appendSpaceFlags(v)
	}
	base := ""
	if v, ok := os.LookupEnv(rfKey); ok && strings.TrimSpace(v) != "" {
		base = strings.TrimSpace(v)
	} else {
		var buildFlags string
		for _, p := range cargoConfigPaths(dir) {
			data, err := os.ReadFile(p) //nolint:gosec // project or user Cargo config
			if err != nil {
				continue
			}
			var cfg struct {
				Build struct {
					Rustflags any `toml:"rustflags"`
				} `toml:"build"`
				Target map[string]struct {
					Rustflags any `toml:"rustflags"`
				} `toml:"target"`
			}
			if toml.Unmarshal(data, &cfg) != nil {
				continue
			}
			if t, ok := cfg.Target[target]; ok {
				if s := parseCargoRustflags(t.Rustflags); s != "" {
					base = s
					break
				}
			}
			if buildFlags == "" {
				buildFlags = parseCargoRustflags(cfg.Build.Rustflags)
			}
		}
		if base == "" {
			if v, ok := os.LookupEnv("CARGO_BUILD_RUSTFLAGS"); ok && strings.TrimSpace(v) != "" {
				base = strings.TrimSpace(v)
			} else {
				base = buildFlags
			}
		}
	}
	return rfKey + "=" + appendSpaceFlags(base)
}

// rustLinkerConfigured reports whether the user already configured a linker
// for target via environment variables or Cargo config files.
func rustLinkerConfigured(dir, target, envPrefix string) bool {
	if v, ok := os.LookupEnv(envPrefix + "_LINKER"); ok && strings.TrimSpace(v) != "" {
		return true
	}
	for _, p := range cargoConfigPaths(dir) {
		data, err := os.ReadFile(p) //nolint:gosec // project or user Cargo config
		if err != nil {
			continue
		}
		var cfg struct {
			Target map[string]struct {
				Linker string `toml:"linker"`
			} `toml:"target"`
		}
		if toml.Unmarshal(data, &cfg) != nil {
			continue
		}
		if t, ok := cfg.Target[target]; ok && strings.TrimSpace(t.Linker) != "" {
			return true
		}
	}
	return false
}

// rustCrossEnv checks target availability (when rustc is present) and, when
// cross-compiling without an explicit linker, configures either an installed
// musl-gcc cross-linker or Rust's bundled rust-lld for static musl linking.
func rustCrossEnv(ctx context.Context, dir string, sb Sandbox, platform Platform, target string) ([]string, error) {
	sysroot, hostTriple, hasRustc := rustcToolchainInfo(ctx, dir, sb)
	if hasRustc {
		rustlib := filepath.Join(sysroot, "lib", "rustlib")
		if info, err := os.Stat(rustlib); err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(rustlib, target)); os.IsNotExist(err) {
				return nil, fmt.Errorf("target %s is not installed (run: rustup target add %s)", target, target)
			}
		}
	}

	if rustHostGOOS == "linux" && platform.Arch == rustHostGOARCH {
		return nil, nil
	}

	prefix := "CARGO_TARGET_" + strings.ToUpper(strings.ReplaceAll(target, "-", "_"))
	if rustLinkerConfigured(dir, target, prefix) {
		return nil, nil
	}

	muslArch := "x86_64"
	if platform.Arch == "arm64" {
		muslArch = "aarch64"
	}
	if gccPath, err := builderLookPath(muslArch + "-linux-musl-gcc"); err == nil {
		return []string{prefix + "_LINKER=" + gccPath}, nil
	}

	if hasRustc {
		lldName := "rust-lld"
		if rustHostGOOS == "windows" {
			lldName = "rust-lld.exe"
		}
		lldPath := filepath.Join(sysroot, "lib", "rustlib", hostTriple, "bin", lldName)
		if fileExists(lldPath) {
			return []string{
				prefix + "_LINKER=" + lldPath,
				rustLLDFlagsEnv(dir, target, prefix+"_RUSTFLAGS"),
			}, nil
		}
	}
	return nil, nil
}

// Build compiles a Rust project into a static ELF binary using
// `cargo build --release --target <arch>-unknown-linux-musl`.
// Requires the musl target to be installed: `rustup target add <arch>-unknown-linux-musl`.
func (r *RustDriver) Build(ctx context.Context, dir string, opts Options) (BuildResult, error) {
	platform := opts.Platform
	if platform.OS == "" {
		platform = Platform{OS: "linux", Arch: runtime.GOARCH}
	}
	target := platform.RustTarget()

	crossEnv, err := rustCrossEnv(ctx, dir, opts.Sandbox, platform, target)
	if err != nil {
		return BuildResult{}, fmt.Errorf("rust driver: %w", err)
	}

	args := []string{"build", "--release", "--target", target}
	if len(opts.BuildArgs) > 0 {
		args = append(args, opts.BuildArgs...)
	}

	env := append(Env("CARGO_BUILD_TARGET="+target), crossEnv...)
	if !rustStripConfigured(dir) {
		// Symbols and debug info are a large share of a release binary and a
		// unikernel never reads them.
		env = append(env, "CARGO_PROFILE_RELEASE_STRIP=symbols")
	}
	cmd, done, err := opts.Sandbox.Command(ctx, Step{Dir: dir, Network: true, Env: env}, "cargo", args...)
	if err != nil {
		return BuildResult{}, fmt.Errorf("rust driver: %w", err)
	}
	w := opts.buildOutput()
	cmd.Stdout = w
	cmd.Stderr = w
	err = cmd.Run()
	done()
	if err != nil {
		return BuildResult{}, fmt.Errorf("rust driver: cargo build: %w", err)
	}

	binaryName, err := rustBinaryName(dir)
	if err != nil {
		return BuildResult{}, fmt.Errorf("build dependencies: %w", err)
	}

	binPath := filepath.Join(dir, "target", target, "release", binaryName)
	info, err := os.Lstat(binPath)
	if err != nil {
		return BuildResult{}, fmt.Errorf("rust driver: binary not found at %s: %w", binPath, err)
	}
	if !info.Mode().IsRegular() {
		return BuildResult{}, fmt.Errorf("rust driver: %s is not a regular file: did a build step replace it?", binPath)
	}

	tmpBin, err := os.CreateTemp("", "jerboa-rust-build-*")
	if err != nil {
		return BuildResult{}, fmt.Errorf("rust driver: create temp: %w", err)
	}
	tmpPath := tmpBin.Name()
	tmpBin.Close()

	if err := copyFile(binPath, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return BuildResult{}, fmt.Errorf("rust driver: copy binary: %w", err)
	}

	return BuildResult{BinaryPath: tmpPath}, nil
}

// rustBinaryName reads the package name from Cargo.toml.
func rustBinaryName(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "Cargo.toml"))
	if err != nil {
		return "", fmt.Errorf("rust driver: read Cargo.toml: %w", err)
	}

	var cargo struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
	}
	if err := toml.Unmarshal(data, &cargo); err != nil {
		return "", fmt.Errorf("rust driver: parse Cargo.toml: %w", err)
	}
	if cargo.Package.Name == "" {
		return "", fmt.Errorf("rust driver: Cargo.toml missing package.name")
	}
	return cargo.Package.Name, nil
}

// copyFile copies src to dst, preserving permissions.
//
// src is a build output in the project, which the build steps could have
// replaced with a link: it is opened without following one.
func copyFile(src, dst string) error {
	in, info, err := OpenRegular(src)
	if err != nil {
		return fmt.Errorf("copy open src: %w", err)
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("copy create dst: %w", err)
	}
	defer out.Close()

	if _, err := out.ReadFrom(in); err != nil {
		return fmt.Errorf("copy data: %w", err)
	}

	if err := os.Chmod(dst, info.Mode()); err != nil {
		return fmt.Errorf("copy chmod: %w", err)
	}
	return nil
}

// GoDriver builds Go projects into static ELF binaries.
type GoDriver struct{}

// Lang returns LangGo.
func (g *GoDriver) Lang() Lang { return LangGo }

// Detect checks for go.mod in dir.
func (g *GoDriver) Detect(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	return err == nil
}

// Build compiles a Go project with CGO_ENABLED=0 and returns the binary path.
func (g *GoDriver) Build(ctx context.Context, dir string, opts Options) (BuildResult, error) {
	platform := opts.Platform
	if platform.OS == "" {
		// Unikernel images always run on Linux; default to Linux regardless of
		// the host OS. Preserve host architecture when it's a supported target.
		arch := runtime.GOARCH
		if arch != "amd64" && arch != "arm64" {
			arch = "amd64"
		}
		platform = Platform{OS: "linux", Arch: arch}
	}

	output := filepath.Join(dir, ".jerboa-build-binary")
	if platform.OS == "windows" {
		output += ".exe"
	}

	// Strip symbol tables and DWARF (-s -w) and trim host paths (-trimpath):
	// guest binaries are never debugged in-image, and smaller binaries mean
	// smaller unikernel images and faster mkfs/uploads. User BuildArgs are
	// appended after these, so an explicit -ldflags there takes precedence.
	args := []string{"build", "-trimpath", "-ldflags=-s -w", "-o", output}
	if len(opts.BuildArgs) > 0 {
		args = append(args, opts.BuildArgs...)
	}
	if opts.Entrypoint != "" {
		args = append(args, opts.Entrypoint)
	}

	// A binary left by an earlier build must not be taken for this one's if
	// the compiler reports success without writing anything.
	if err := os.Remove(output); err != nil && !os.IsNotExist(err) {
		return BuildResult{}, fmt.Errorf("go build: remove previous binary: %w", err)
	}

	env := append(Env(platform.GoCrossCompileEnv()...), opts.Env...)
	cmd, done, err := opts.Sandbox.Command(ctx, Step{Dir: dir, Network: true, Env: env}, "go", args...)
	if err != nil {
		return BuildResult{}, fmt.Errorf("go build: %w", err)
	}
	w := opts.buildOutput()
	cmd.Stdout = w
	cmd.Stderr = w
	err = cmd.Run()
	done()
	if err != nil {
		return BuildResult{}, fmt.Errorf("go build: %w", err)
	}

	// Lstat: the project's build steps write here, and a link in the
	// output's place would have a host file packaged as the program.
	info, err := os.Lstat(output)
	if err != nil {
		return BuildResult{}, fmt.Errorf("go build: the compiler produced no binary (is the entrypoint a main package?): %w", err)
	}
	if !info.Mode().IsRegular() {
		return BuildResult{}, fmt.Errorf("go build: %s is not a regular file: did a build step replace it?", output)
	}

	abs, err := filepath.Abs(output)
	if err != nil {
		return BuildResult{}, fmt.Errorf("go build: resolve output path: %w", err)
	}

	return BuildResult{
		BinaryPath: abs,
		Entrypoint: opts.Entrypoint,
	}, nil
}
