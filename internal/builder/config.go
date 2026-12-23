package builder

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/imageconfig"
	"github.com/AitorConS/jerboa/internal/naming"
)

const ConfigFileName = "unikernel.toml"

type Config struct {
	// From names a base image to build on top of (e.g. "jerboa/python:3.12").
	// Files, program, args, env, user, cwd, fork, memory, cpus and ports are
	// inherited from the base image unless overridden in this project.
	From    string        `toml:"from"`
	Build   BuildConfig   `toml:"build"`
	Run     RunConfig     `toml:"run"`
	Env     EnvConfig     `toml:"env"`
	Program ProgramConfig `toml:"program"`
	Copy    []CopyConfig  `toml:"copy"`
	Stages  []StageConfig `toml:"stages"`
	// Templates are the configuration files a run renders from its
	// environment (see internal/imageconfig).
	Templates TemplatesConfig `toml:"templates"`
	// Init is how the image's database is initialized from the environment
	// the first time a volume holds its data.
	Init *InitConfig `toml:"init"`
	// ArgsDefined, PortsDefined and ForkDefined report whether [program] args,
	// [run] ports or [program] fork were explicitly present in unikernel.toml
	// (even as [] or 0), so builds with `from` can distinguish "clear inherited
	// values" from "omitted".
	ArgsDefined  bool `toml:"-"`
	PortsDefined bool `toml:"-"`
	ForkDefined  bool `toml:"-"`
}

// CopyConfig is one [[copy]] entry in unikernel.toml: copies a project file
// or directory (Src, relative to the project root) into the image at Dst
// (an absolute guest path).
type CopyConfig struct {
	Src string `toml:"src"`
	Dst string `toml:"dst"`
}

// InitConfig is [init].
type InitConfig struct {
	Engine   string `toml:"engine"`
	Data     string `toml:"data"`
	Port     int    `toml:"port"`
	User     string `toml:"user"`
	Password string `toml:"password"`
	Database string `toml:"database"`
}

// ImageSpec is what the image says of its templates and initialization, as
// imageconfig reads it; nil when it has neither.
func (c *Config) ImageSpec() *imageconfig.Spec {
	if c == nil {
		return nil
	}
	s := c.Templates.Spec()
	if c.Init == nil {
		return s
	}
	if s == nil {
		s = &imageconfig.Spec{Version: imageconfig.SpecVersion}
	}
	i := *c.Init
	s.Init = &imageconfig.Init{Engine: i.Engine, Data: i.Data, Port: i.Port, User: i.User, Password: i.Password, Database: i.Database}
	// The engine's variables are the image's whether [templates.vars]
	// declares them or not; its passwords are secret, so they never stay in
	// the program's environment.
	for _, n := range imageconfig.EngineVars(s.Init) {
		if _, ok := s.Vars[n]; ok {
			continue
		}
		if s.Vars == nil {
			s.Vars = map[string]imageconfig.Var{}
		}
		s.Vars[n] = imageconfig.Var{Secret: strings.HasSuffix(n, "_PASSWORD")}
	}
	return s
}

// TemplatesConfig is [templates]: which files of the image are templates
// and the variables they take, [templates.vars.NAME].
type TemplatesConfig struct {
	Files []string               `toml:"files"`
	Vars  map[string]TemplateVar `toml:"vars"`
}

// TemplateVar is one [templates.vars.NAME] table.
type TemplateVar struct {
	Default     *string `toml:"default"`
	Required    bool    `toml:"required"`
	Secret      bool    `toml:"secret"`
	Multiline   bool    `toml:"multiline"`
	Pattern     string  `toml:"pattern"`
	Description string  `toml:"description"`
}

// Spec is the templates of the image as imageconfig reads them; nil when
// [templates] lists no file.
func (t TemplatesConfig) Spec() *imageconfig.Spec {
	if len(t.Files) == 0 && len(t.Vars) == 0 {
		return nil
	}
	s := &imageconfig.Spec{Version: imageconfig.SpecVersion, Files: append([]string(nil), t.Files...)}
	if len(t.Vars) > 0 {
		s.Vars = map[string]imageconfig.Var{}
		for name, v := range t.Vars {
			s.Vars[name] = imageconfig.Var{Default: v.Default, Required: v.Required, Secret: v.Secret, Multiline: v.Multiline, Pattern: v.Pattern, Description: v.Description}
		}
	}
	return s
}

type BuildConfig struct {
	Lang       string   `toml:"lang"`
	Entrypoint string   `toml:"entrypoint"`
	Args       []string `toml:"args"`
	// Pkgs lists packages to include in the image (e.g. "postgresql:18.7"
	// for ops packages, "node:20" for jerboa packages). Declaring them here makes
	// `jerboa build .` self-contained; the --pkg flag appends to this list.
	Pkgs []string `toml:"pkgs"`
	// PkgSource selects where Pkgs are resolved from: "ops" (the nanovms/ops
	// ecosystem, the current default) or "jerboa" (the first-party index).
	// An explicit --pkg-source flag overrides this value.
	PkgSource string `toml:"pkg_source"`
	// Run lists shell commands to execute before the language driver packages the project.
	// Equivalent to RUN instructions in a Dockerfile — use for build steps like
	// "npm run build", "nuxt build", "python manage.py collectstatic", etc.
	Run []string `toml:"run"`
	// DiskSize sets the minimum image file size passed to mkfs (e.g. "512M", "1G").
	// Use when the default content-based image size leaves insufficient free space
	// for runtime writes (e.g. database temp tablespaces, log files).
	DiskSize string `toml:"disk_size"`
	// Layout was the disk layout of an image of the C kernel. It is read so
	// that a file which sets it still loads, and is otherwise ignored: an
	// image of the Rust kernel is a root file system with no boot code.
	Layout string `toml:"layout"`
	// Include is an allowlist of project paths to package for interpreted
	// languages (node, python, raw). Empty packages every file that .unignore
	// lets through. See IncludeMatcher for the pattern syntax.
	Include []string `toml:"include"`
	// Dirs lists absolute directories to create (empty) inside the image —
	// analogous to a Dockerfile's mkdir/VOLUME. Use for volume mount points (a
	// volume can only be mounted onto a directory that already exists in the
	// root image) and for scratch paths the program writes to at runtime.
	Dirs []string `toml:"dirs"`
	// InstallScripts lets the Node package manager run dependencies' install
	// scripts (preinstall, install, postinstall). Off by default: they run on
	// the build machine.
	InstallScripts bool `toml:"install_scripts"`
	// PackageManager selects the Node.js package manager for lang = "node"
	// builds ("npm", "pnpm", "yarn", or "bun"). When empty, Jerboa detects it
	// from package.json's "packageManager" field, lockfiles, or PATH.
	PackageManager string `toml:"package_manager"`
	// Sandbox, true when unset, confines the build steps that run on the
	// build machine ([build] run and the language tools; see Sandbox).
	// false runs them directly.
	Sandbox *bool `toml:"sandbox"`
	// Network lets [build] run commands reach the network. Off by default;
	// the language tools always may, to fetch dependencies.
	Network bool `toml:"network"`
}

// BuildSandbox returns the sandbox the build steps run in.
func (c *Config) BuildSandbox() Sandbox {
	if c == nil || c.Build.Sandbox == nil {
		return Sandbox{}
	}
	return Sandbox{Off: !*c.Build.Sandbox}
}

type RunConfig struct {
	Memory string   `toml:"memory"`
	CPUs   int      `toml:"cpus"`
	Ports  []string `toml:"ports"`
}

// StageConfig defines a build stage in a multi-stage unikernel.toml.
// Each stage can use a different language and copy artifacts from
// a previous stage into the final image.
type StageConfig struct {
	// Name is the stage identifier (required). Referenced by CopyFrom.
	Name string `toml:"name"`
	// Lang is the build language for this stage (e.g. "go", "node").
	Lang string `toml:"lang"`
	// Entrypoint overrides the default entrypoint for the language.
	Entrypoint string `toml:"entrypoint"`
	// Args are extra arguments passed to the build tool.
	Args []string `toml:"args"`
	// CopyFrom lists artifacts to copy from other stages.
	CopyFrom []CopyFromConfig `toml:"copy_from"`
}

// CopyFromConfig describes a file to copy from a previous build stage.
type CopyFromConfig struct {
	// Stage is the name of the source stage.
	Stage string `toml:"stage"`
	// Src is the file path within the source stage's build output.
	Src string `toml:"src"`
	// Dst is the destination path in the current stage (defaults to Src basename).
	Dst string `toml:"dst"`
}

type EnvConfig map[string]string

// ProgramConfig declares the runtime entrypoint for lang = "raw" builds —
// analogous to Docker's ENTRYPOINT (Path) + CMD (Args). Path is resolved
// against the package files supplied via --pkg; Args are passed through
// literally as the program's argv[1..].
//
// User, Cwd and Fork apply to every build, raw or not: who the program runs
// as ("UID:GID", like Docker's USER with numbers), the directory it starts
// in (WORKDIR), and the most processes it may have at once. Fork turns on
// the kernel's fork capability (fork without exec) for servers that fork
// workers, such as PostgreSQL; 0, the default, is a program that cannot.
type ProgramConfig struct {
	Path    string   `toml:"path"`
	Args    []string `toml:"args"`
	User    string   `toml:"user"`
	Cwd     string   `toml:"cwd"`
	Fork    int      `toml:"fork"`
	Name    string   `toml:"name"`
	Version string   `toml:"version"`
}

func LoadConfig(dir string) (*Config, error) {
	path := filepath.Join(dir, ConfigFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return parseConfig(path, data)
}

// LoadConfigFile loads a config from an explicit file path (the -f/--file flag).
// Unlike LoadConfig, a missing file is an error: the user named a specific file.
func LoadConfigFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return parseConfig(path, data)
}

func parseConfig(path string, data []byte) (*Config, error) {
	var cfg Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.ArgsDefined = cfg.Program.Args != nil
	cfg.PortsDefined = cfg.Run.Ports != nil
	var presence struct {
		Program struct {
			Fork *int `toml:"fork"`
		} `toml:"program"`
	}
	if err := toml.Unmarshal(data, &presence); err == nil {
		cfg.ForkDefined = presence.Program.Fork != nil
	}

	if err := validateConfig(&cfg); err != nil {
		return nil, fmt.Errorf("validate config %s: %w", path, err)
	}

	return &cfg, nil
}

func validateConfig(cfg *Config) error {
	if cfg.From != "" {
		if err := validateFromRef(cfg.From); err != nil {
			return fmt.Errorf("from: %w", err)
		}
	}

	if cfg.Build.Lang != "" {
		if _, err := ParseLang(cfg.Build.Lang); err != nil {
			return fmt.Errorf("build.lang: %w", err)
		}
	}
	if cfg.Build.PackageManager != "" {
		if _, err := ParseNodePackageManager(cfg.Build.PackageManager); err != nil {
			return fmt.Errorf("build.package_manager: %w", err)
		}
	}

	// [program] path is valid for raw builds and for images built on top of a
	// base image (from), where the project may override the base's program.
	if !strings.EqualFold(cfg.Build.Lang, "raw") && cfg.From == "" && cfg.Program.Path != "" {
		return fmt.Errorf(`program: only valid when build.lang = "raw" or from is set`)
	}

	for i, c := range cfg.Copy {
		if err := validateCopy(c); err != nil {
			return fmt.Errorf("copy[%d]: %w", i, err)
		}
	}

	if err := (image.Process{User: cfg.Program.User, Cwd: cfg.Program.Cwd, Fork: cfg.Program.Fork}).Validate(); err != nil {
		return err
	}
	if cfg.Program.Name != "" {
		if err := validateProgramIdent(cfg.Program.Name); err != nil {
			return fmt.Errorf("program.name: %w", err)
		}
	}
	if cfg.Program.Version != "" {
		if err := validateProgramIdent(cfg.Program.Version); err != nil {
			return fmt.Errorf("program.version: %w", err)
		}
	}

	if spec := cfg.ImageSpec(); spec != nil {
		if err := spec.Validate(); err != nil {
			return err
		}
	}

	if len(cfg.Build.Pkgs) > 0 {
		return fmt.Errorf(`build.pkgs was removed in 0.1.0: use top-level from = "<image>" (or lang = "raw" with [[copy]]) instead`)
	}
	if cfg.Build.PkgSource != "" {
		return fmt.Errorf(`build.pkg_source was removed in 0.1.0: packages and the ops catalog were removed; use top-level from = "<image>" instead`)
	}

	if cfg.Run.Memory != "" {
		if err := validateMemory(cfg.Run.Memory); err != nil {
			return fmt.Errorf("run.memory: %w", err)
		}
	}

	if cfg.Run.CPUs < 0 {
		return fmt.Errorf("run.cpus: must be non-negative, got %d", cfg.Run.CPUs)
	}

	for i, p := range cfg.Run.Ports {
		if err := validatePortSpec(p); err != nil {
			return fmt.Errorf("run.ports[%d]: %w", i, err)
		}
	}

	if err := validateStages(cfg.Stages); err != nil {
		return err
	}

	for i, d := range cfg.Build.Dirs {
		if err := validateDir(d); err != nil {
			return fmt.Errorf("build.dirs[%d]: %w", i, err)
		}
	}

	return nil
}

// validateFromRef accepts a local image name[:tag], a registry reference
// (namespace/name[:tag][@sha256:...]), or a sha256:<hex> disk digest.
func validateFromRef(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("base image reference cannot be empty")
	}
	if strings.ContainsAny(ref, " \t\r\n\x00") {
		return fmt.Errorf("invalid base image reference %q", ref)
	}
	if hexPart, ok := strings.CutPrefix(ref, "sha256:"); ok {
		if len(hexPart) != 64 || strings.TrimLeft(hexPart, "0123456789abcdefABCDEF") != "" {
			return fmt.Errorf("invalid base image digest %q", ref)
		}
		return nil
	}
	if strings.Contains(ref, "/") {
		if _, err := naming.ParseImageReference(ref); err != nil {
			return err
		}
		return nil
	}
	name, tag, hasTag := strings.Cut(ref, ":")
	if hasTag && tag == "" {
		return fmt.Errorf("invalid base image reference %q: empty tag", ref)
	}
	return naming.ValidateLocalImageName(name, tag)
}

// validateCopy checks that a [[copy]] entry's Src stays inside the project
// (relative, no "..") and Dst is a clean absolute guest path (no "..").
func validateCopy(c CopyConfig) error {
	if strings.TrimSpace(c.Src) == "" {
		return fmt.Errorf("src is required")
	}
	if strings.ContainsRune(c.Src, 0) {
		return fmt.Errorf("src contains NUL byte")
	}
	if filepath.IsAbs(c.Src) || strings.HasPrefix(c.Src, "/") || strings.HasPrefix(c.Src, `\`) {
		return fmt.Errorf("src must be relative to the project root, got %q", c.Src)
	}
	// Reject Windows drive-prefixed paths (e.g. C:foo) on every host.
	if len(c.Src) >= 2 && c.Src[1] == ':' {
		return fmt.Errorf("src must be relative to the project root, got %q", c.Src)
	}
	for _, part := range strings.Split(strings.ReplaceAll(c.Src, `\`, "/"), "/") {
		if part == ".." {
			return fmt.Errorf("src must not escape the project root, got %q", c.Src)
		}
	}
	if strings.TrimSpace(c.Dst) == "" {
		return fmt.Errorf("dst is required")
	}
	if strings.ContainsRune(c.Dst, 0) {
		return fmt.Errorf("dst contains NUL byte")
	}
	dst := filepath.ToSlash(c.Dst)
	if !strings.HasPrefix(dst, "/") {
		return fmt.Errorf("dst must be an absolute path inside the image, got %q", c.Dst)
	}
	for _, part := range strings.Split(dst, "/") {
		if part == ".." {
			return fmt.Errorf("dst must not contain %q, got %q", "..", c.Dst)
		}
	}
	return nil
}

// validateProgramIdent restricts SBOM component names and versions to safe
// PURL-friendly ASCII characters ([A-Za-z0-9._+-]) with no leading dot/dash.
func validateProgramIdent(val string) error {
	if val == "" || len(val) > 128 {
		return fmt.Errorf("invalid identifier %q", val)
	}
	if val[0] == '.' || val[0] == '-' {
		return fmt.Errorf("invalid identifier %q", val)
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '+' || c == '-'
		if !ok {
			return fmt.Errorf("invalid character %q in %q", c, val)
		}
	}
	return nil
}

// validateDir checks that a dirs entry is a usable absolute, in-image path.
// Paths are slash-style (image paths), must be absolute, and may not escape
// the image root via "..".
func validateDir(d string) error {
	if strings.TrimSpace(d) == "" {
		return fmt.Errorf("empty directory path")
	}
	s := filepath.ToSlash(d)
	if !strings.HasPrefix(s, "/") {
		return fmt.Errorf("must be an absolute path, got %q", d)
	}
	for _, part := range strings.Split(s, "/") {
		if part == ".." {
			return fmt.Errorf("must not contain %q, got %q", "..", d)
		}
	}
	return nil
}

func validateStages(stages []StageConfig) error {
	seen := make(map[string]bool)
	for i, s := range stages {
		if s.Name == "" {
			return fmt.Errorf("stages[%d]: name is required", i)
		}
		if s.Lang == "" {
			return fmt.Errorf("stages[%d].name=%s: lang is required", i, s.Name)
		}
		if _, err := ParseLang(s.Lang); err != nil {
			return fmt.Errorf("stages[%d].name=%s: %w", i, s.Name, err)
		}
		if seen[s.Name] {
			return fmt.Errorf("stages[%d]: duplicate stage name %q", i, s.Name)
		}
		seen[s.Name] = true

		for j, cf := range s.CopyFrom {
			if cf.Stage == "" {
				return fmt.Errorf("stages[%d].copy_from[%d]: stage is required", i, j)
			}
			if cf.Src == "" {
				return fmt.Errorf("stages[%d].copy_from[%d]: src is required", i, j)
			}
			if cf.Stage == s.Name {
				return fmt.Errorf("stages[%d].copy_from[%d]: cannot copy from self (%q)", i, j, cf.Stage)
			}
		}
	}

	for i, s := range stages {
		for j, cf := range s.CopyFrom {
			if !seen[cf.Stage] {
				return fmt.Errorf("stages[%d].copy_from[%d]: unknown stage %q", i, j, cf.Stage)
			}
		}
	}

	return nil
}

func validateMemory(m string) error {
	if m == "" {
		return nil
	}
	s := strings.ToLower(m)
	if !strings.HasSuffix(s, "m") && !strings.HasSuffix(s, "g") && !strings.HasSuffix(s, "mi") && !strings.HasSuffix(s, "gi") {
		return fmt.Errorf("invalid memory format %q: use e.g. 256M or 1G", m)
	}
	numStr := strings.TrimRight(s, "mgi")
	if numStr == "" {
		return fmt.Errorf("invalid memory format %q: missing number", m)
	}
	for _, ch := range numStr {
		if ch < '0' || ch > '9' {
			return fmt.Errorf("invalid memory format %q: non-digit character", m)
		}
	}
	if numStr == "0" {
		return fmt.Errorf("invalid memory format %q: zero value", m)
	}
	return nil
}

func validatePortSpec(p string) error {
	parts := strings.SplitN(p, ":", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid port spec %q: expected host:guest format", p)
	}
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("invalid port spec %q: empty host or guest port", p)
		}
	}
	return nil
}

// ValidatePkgSource checks that s names a known package source.
func ValidatePkgSource(s string) error {
	switch s {
	case "ops", "jerboa":
		return nil
	default:
		return fmt.Errorf("unknown package source %q: use \"ops\" or \"jerboa\"", s)
	}
}

func (c *Config) LangHint() Lang {
	if c == nil || c.Build.Lang == "" {
		return LangUnknown
	}
	lang, _ := ParseLang(c.Build.Lang)
	return lang
}

// HasStages returns true if the config defines multi-stage build stages.
func (c *Config) HasStages() bool {
	return c != nil && len(c.Stages) > 0
}
