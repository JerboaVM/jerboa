package image

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/stretchr/testify/require"
)

func successCmd() *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/c", "exit", "0")
	}
	return exec.Command("true")
}

func failureCmd() *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/c", "exit", "1")
	}
	return exec.Command("false")
}

func TestBuildManifest_NoPkgFiles(t *testing.T) {
	got := manifestOf(BuildConfig{BinaryPath: filepath.FromSlash("/usr/bin/hello")})
	require.Contains(t, got, "program:/program")
	require.Contains(t, got, "program:(contents:(host:")
	require.NotContains(t, got, "node")
}

func TestBuildManifest_WithPkgFiles(t *testing.T) {
	pkgFiles := []pkg.File{
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages/node/20.11.0/files/bin/node"), GuestPath: "node"},
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages/node/20.11.0/files/lib/libnode.so"), GuestPath: "libnode.so"},
	}
	got := manifestOf(BuildConfig{BinaryPath: filepath.FromSlash("/usr/bin/hello"), PkgFiles: pkgFiles})
	require.Contains(t, got, "program:/program")
	require.Contains(t, got, "node:(contents:(host:")
	require.Contains(t, got, "libnode.so:(contents:(host:")
}

func TestBuildManifest_ProgramPath(t *testing.T) {
	// A raw/ops program runs from its real package path so it can locate its
	// installation prefix and $ORIGIN-relative libraries. The program field,
	// argv[0], and the in-image binary node all use that path — not /program.
	pkgFiles := []pkg.File{
		{HostPath: filepath.FromSlash("/pkgs/postgres/sysroot/usr/local/postgresql/bin/postgres"), GuestPath: "usr/local/postgresql/bin/postgres"},
		{HostPath: filepath.FromSlash("/pkgs/postgres/sysroot/usr/local/postgresql/lib/libpq.so.5"), GuestPath: "usr/local/postgresql/lib/libpq.so.5"},
	}
	got := manifestOf(BuildConfig{
		BinaryPath:  filepath.FromSlash("/pkgs/postgres/sysroot/usr/local/postgresql/bin/postgres"),
		ProgramPath: "usr/local/postgresql/bin/postgres",
		PkgFiles:    pkgFiles,
		Args:        []string{"-D", "/var/lib/postgresql/data"},
	})
	require.Contains(t, got, "program:/usr/local/postgresql/bin/postgres")
	require.NotContains(t, got, "program:/program\n")
	require.Contains(t, got, "arguments:(0:/usr/local/postgresql/bin/postgres 1:-D 2:/var/lib/postgresql/data)")
	// The binary node lives under its real path, not a flat /program node.
	require.Contains(t, got, "postgres:(contents:(host:")
	require.Contains(t, got, "libpq.so.5:(contents:(host:")
}

func TestBuildManifest_ProgramPathRootFallback(t *testing.T) {
	// A ProgramPath that normalizes to the image root must not produce program:/
	// or place the binary at "". It falls back to the flat /program layout.
	for _, p := range []string{"/", ".", "bin/.."} {
		got := manifestOf(BuildConfig{
			BinaryPath:  filepath.FromSlash("/usr/bin/hello"),
			ProgramPath: p,
		})
		require.Contains(t, got, "program:/program", "ProgramPath %q should fall back to /program", p)
		require.NotContains(t, got, "program:/\n")
	}
}

func TestBuildManifest_OpsSysrootPkgFiles(t *testing.T) {
	pkgFiles := []pkg.File{
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages-ops/eyberg/node_v16/files/node"), GuestPath: "node"},
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages-ops/eyberg/node_v16/files/sysroot/lib/x86_64-linux-gnu/libnss_dns.so.2"), GuestPath: "lib/x86_64-linux-gnu/libnss_dns.so.2"},
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages-ops/eyberg/node_v16/files/sysroot/etc/ssl/certs/ca-certificates.crt"), GuestPath: "etc/ssl/certs/ca-certificates.crt"},
	}
	got := manifestOf(BuildConfig{BinaryPath: filepath.FromSlash("/usr/bin/hello"), PkgFiles: pkgFiles})
	require.Contains(t, got, "node:(contents:(host:")
	// Nested tree — no slash-separated flat manifest keys (the tuple parser rejects them).
	// Check key form "foo/bar:" is absent; host path may still contain the substring.
	require.NotContains(t, got, "lib/x86_64-linux-gnu:(")
	require.NotContains(t, got, "etc/ssl/certs:(")
	require.Contains(t, got, "lib:(\n")
	require.Contains(t, got, "x86_64-linux-gnu:(\n")
	require.Contains(t, got, "libnss_dns.so.2:(contents:(host:")
	require.Contains(t, got, "etc:(\n")
	require.Contains(t, got, "ca-certificates.crt:(contents:(host:")
}

func TestBuildManifest_NamesWithSpecialChars(t *testing.T) {
	pkgFiles := []pkg.File{
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages-ops/eyberg/python_3.10.6/files/sysroot/usr/lib/python3.10/site-packages/jaraco/text/Lorem ipsum.txt"), GuestPath: "usr/lib/python3.10/site-packages/jaraco/text/Lorem ipsum.txt"},
		{HostPath: filepath.FromSlash("/home/user/.jerboa/packages-ops/eyberg/python_3.10.6/files/sysroot/usr/lib/python3.10/site-packages/setuptools/script (dev).tmpl"), GuestPath: "usr/lib/python3.10/site-packages/setuptools/script (dev).tmpl"},
	}
	got := manifestOf(BuildConfig{BinaryPath: filepath.FromSlash("/usr/bin/hello"), PkgFiles: pkgFiles})

	// Names containing characters the tuple parser treats as terminators
	// (whitespace, parens) must be quoted, or the parser misreads them —
	// e.g. "Lorem ipsum.txt" unquoted is read as name "Lorem", landing on
	// 'i' (of "ipsum") where ':' is expected: "unknown property discriminator 105".
	require.Contains(t, got, `"Lorem ipsum.txt":(contents:(host:`)
	require.Contains(t, got, `"script (dev).tmpl":(contents:(host:`)
	require.NotContains(t, got, "Lorem ipsum.txt:(contents:(host:")
	require.NotContains(t, got, "script (dev).tmpl:(contents:(host:")

	// host path values are quoted too — they embed the (possibly
	// space/paren-containing) filename and would hit the same value_terminal
	// truncation ("unknown property discriminator 41" for an unmatched ')').
	require.Contains(t, got, `(contents:(host:"`)
	require.Contains(t, got, `Lorem ipsum.txt"))`)
	require.Contains(t, got, `script (dev).tmpl"))`)
}

func TestBuildManifest_PkgFilesIntegration(t *testing.T) {
	pkgDir := t.TempDir()
	binDir := filepath.Join(pkgDir, "bin")
	libDir := filepath.Join(pkgDir, "lib")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, os.MkdirAll(libDir, 0o755))

	binPath := filepath.Join(binDir, "myapp")
	libPath := filepath.Join(libDir, "libmyapp.so")
	require.NoError(t, os.WriteFile(binPath, []byte("binary"), 0o755))
	require.NoError(t, os.WriteFile(libPath, []byte("sharedlib"), 0o644))

	pkgFiles := []pkg.File{
		{HostPath: binPath, GuestPath: "myapp"},
		{HostPath: libPath, GuestPath: "libmyapp.so"},
	}
	got := manifestOf(BuildConfig{BinaryPath: binPath, PkgFiles: pkgFiles})

	require.Contains(t, got, "myapp:(contents:(host:")
	require.Contains(t, got, "libmyapp.so:(contents:(host:")
	require.Contains(t, got, "program:/program")

	lines := strings.Count(got, ":(contents:(host:")
	require.Equal(t, 3, lines)
}

func TestBuildManifest_WithEnv(t *testing.T) {
	env := map[string]string{
		"HOME":             "/",
		"PYTHONPATH":       "/packages",
		"PYTHONUNBUFFERED": "1",
	}
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/python3"),
		Env:        env,
	})
	require.Contains(t, got, "HOME:/")
	require.Contains(t, got, "PYTHONPATH:/packages")
	require.Contains(t, got, "PYTHONUNBUFFERED:1")
	// Keys must be sorted alphabetically within environment:(...)
	homeIdx := strings.Index(got, "HOME:/")
	pathIdx := strings.Index(got, "PYTHONPATH:")
	require.Less(t, homeIdx, pathIdx, "env keys must be sorted: HOME before PYTHONPATH")
}

// A port no longer bakes a static network section into the manifest; the IP
// is injected at run time (fw_cfg / boot args) from the daemon-assigned TAP IP.
func TestBuildManifest_WithPortHasNoBakedNetwork(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/python3"),
		Port:       8080,
	})
	require.NotContains(t, got, "network:(")
	require.NotContains(t, got, "10.0.2.15")
}

func TestBuildManifest_NoPortNoNetwork(t *testing.T) {
	got := manifestOf(BuildConfig{BinaryPath: filepath.FromSlash("/usr/bin/python3")})
	require.NotContains(t, got, "network:(")
}

func TestBuildManifest_NoArgsNoArguments(t *testing.T) {
	got := manifestOf(BuildConfig{BinaryPath: filepath.FromSlash("/usr/bin/hello")})
	require.NotContains(t, got, "arguments:(")
}

func TestBuildManifest_EntrypointOnly(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/node"),
		Entrypoint: "server.js",
	})
	require.Contains(t, got, "arguments:(0:/program 1:/server.js)")
}

func TestBuildManifest_ArgsOnly(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/java"),
		Args:       []string{"-jar", "/app.jar"},
	})
	require.Contains(t, got, "arguments:(0:/program 1:-jar 2:/app.jar)")
}

func TestBuildManifest_EntrypointAndArgs(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/python3"),
		Entrypoint: "main.py",
		Args:       []string{"--verbose"},
	})
	require.Contains(t, got, "arguments:(0:/program 1:/main.py 2:--verbose)")
}

func TestBuildManifest_ArgsWithSpaceQuoted(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/java"),
		Args:       []string{"-jar", "/My App.jar"},
	})
	require.Contains(t, got, `arguments:(0:/program 1:-jar 2:"/My App.jar")`)
}

func TestBuildManifest_DiskSizeIsNotPadding(t *testing.T) {
	// disk_size is applied when a VM starts; the stored image is not padded.
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/mysqld"),
		DiskSize:   "512M",
	})
	require.NotContains(t, got, "imagesize")
}

func TestBuildRecordsMinDiskSize(t *testing.T) {
	m, err := NewBuilder(makeStore(t)).Build(context.Background(), BuildConfig{
		Name: "db", BinaryPath: writeELF(t, t.TempDir()), BurrowRun: burrowRun(t), DiskSize: "1G",
	})
	require.NoError(t, err)
	require.Equal(t, int64(1<<30), m.Config.MinDiskSize)

	_, err = NewBuilder(makeStore(t)).Build(context.Background(), BuildConfig{
		Name: "db", BinaryPath: writeELF(t, t.TempDir()), BurrowRun: burrowRun(t), DiskSize: "lots",
	})
	require.ErrorContains(t, err, "invalid disk size")
}

func TestParseDiskSize(t *testing.T) {
	for in, want := range map[string]int64{
		"": 0, "4096": 4096, "512K": 512 << 10, "512k": 512 << 10, "64M": 64 << 20,
		"64MB": 64 << 20, "64MiB": 64 << 20, "1G": 1 << 30, "2g": 2 << 30, "0x100000": 1 << 20,
	} {
		got, err := ParseDiskSize(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, bad := range []string{"0", "-1G", "1T", "G", "1.5G", "12Q"} {
		_, err := ParseDiskSize(bad)
		require.Error(t, err, bad)
	}
}

func TestBuildManifest_NoDiskSize(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: filepath.FromSlash("/usr/bin/app"),
	})
	require.NotContains(t, got, "imagesize")
}

func TestManifestValue(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"", `""`},
		{"/", "/"},
		{"1", "1"},
		{"/packages", "/packages"},
		{"/packages:/usr/lib", "/packages:/usr/lib"},
		{"hello world", `"hello world"`},
		{"val(x)", `"val(x)"`},
		{"a]b", `"a]b"`},
		{`q"r`, `"q\"r"`},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			require.Equal(t, tc.want, manifestValue(tc.input))
		})
	}
}

func TestBuildManifest_EmptyValues(t *testing.T) {
	got := manifestOf(BuildConfig{
		BinaryPath: "/program",
		Args:       []string{"--save", "", "--appendonly", "no", ""},
		Env:        map[string]string{"EMPTY": ""},
	})
	require.Contains(t, got, `arguments:(0:/program 1:--save 2:"" 3:--appendonly 4:no 5:"")`)
	require.Contains(t, got, `EMPTY:""`)
}

// manifestOf is the content description ContentUUID hashes, with host paths
// as they are.
func manifestOf(cfg BuildConfig) string {
	return buildManifest(cfg, func(host string) string { return host })
}

// burrowRun is a burrow that writes an image and succeeds.
func burrowRun(t *testing.T) BurrowFunc {
	return (&fakeBurrow{}).run(t)
}

func TestNewBuilder(t *testing.T) {
	s := makeStore(t)
	b := NewBuilder(s)
	require.NotNil(t, b)
	require.Equal(t, s, b.store)
}

func writeELF(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "hello")
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	header[16] = 2   // ET_EXEC
	header[18] = 183 // EM_AARCH64
	header[20] = 1   // EV_CURRENT
	header[52] = 64  // ELF header size
	require.NoError(t, os.WriteFile(p, header, 0o755))
	return p
}

func TestBuild_Success(t *testing.T) {
	s := makeStore(t)
	b := NewBuilder(s)
	dir := t.TempDir()
	binPath := writeELF(t, dir)

	cfg := BuildConfig{
		Name:       "hello",
		Tag:        "v1",
		BinaryPath: binPath,
		BurrowRun:  burrowRun(t),
		Memory:     "512M",
		CPUs:       2,
	}

	m, err := b.Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "hello", m.Name)
	require.Equal(t, "v1", m.Tag)
	require.Equal(t, "512M", m.Config.Memory)
	require.Equal(t, 2, m.Config.CPUs)
	require.Positive(t, m.DiskSize)
	require.True(t, strings.HasPrefix(m.DiskDigest, "sha256:"))
}

func TestBuild_BakesPorts(t *testing.T) {
	s := makeStore(t)
	b := NewBuilder(s)
	dir := t.TempDir()
	binPath := writeELF(t, dir)

	cfg := BuildConfig{
		Name:       "svc",
		BinaryPath: binPath,
		BurrowRun:  burrowRun(t),
		Memory:     "512M",
		CPUs:       2,
		Ports:      []string{"5432:5432"},
	}

	m, err := b.Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"5432:5432"}, m.Config.Ports)
}

func TestBuild_Defaults(t *testing.T) {
	s := makeStore(t)
	b := NewBuilder(s)
	dir := t.TempDir()
	binPath := writeELF(t, dir)

	cfg := BuildConfig{
		Name:       "hello",
		BinaryPath: binPath,
		BurrowRun:  burrowRun(t),
	}

	m, err := b.Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "latest", m.Tag)
	require.Equal(t, "256M", m.Config.Memory)
	require.Equal(t, 1, m.Config.CPUs)
}

// What jerboa run would refuse is not built.
func TestBuild_RefusesRunDefaultsARunWouldRefuse(t *testing.T) {
	b := NewBuilder(makeStore(t))
	burrow := func(context.Context, ...string) *exec.Cmd { return nil }
	for _, cfg := range []BuildConfig{
		{Memory: "2048MB"},
		{Memory: "1.5G"},
		{CPUs: MaxCPUs + 1},
	} {
		cfg.Name, cfg.BinaryPath, cfg.BurrowRun = "hello", "/bin/true", burrow
		_, err := b.Build(context.Background(), cfg)
		require.ErrorContains(t, err, "invalid default", "%+v", cfg)
	}
}

func TestBuild_NotELF(t *testing.T) {
	s := makeStore(t)
	b := NewBuilder(s)
	dir := t.TempDir()
	binPath := filepath.Join(dir, "notelf")
	require.NoError(t, os.WriteFile(binPath, []byte("not an elf binary"), 0o755))

	cfg := BuildConfig{
		Name:       "hello",
		BinaryPath: binPath,
		BurrowRun:  burrowRun(t),
	}

	_, err := b.Build(context.Background(), cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not an ELF binary")
}

func TestBuild_ELFMissingFile(t *testing.T) {
	s := makeStore(t)
	b := NewBuilder(s)

	cfg := BuildConfig{
		Name:       "hello",
		BinaryPath: "/nonexistent/path/to/binary",
		BurrowRun:  burrowRun(t),
	}

	_, err := b.Build(context.Background(), cfg)
	require.Error(t, err)
}

func TestBuild_StorePutFailure(t *testing.T) {
	skipIfRoot(t)
	dir := t.TempDir()

	readonlyDir := filepath.Join(dir, "readonly")
	require.NoError(t, os.MkdirAll(readonlyDir, 0o755))
	sBad, err := NewStore(readonlyDir)
	require.NoError(t, err)

	lockedFile := filepath.Join(readonlyDir, "refs.json")
	require.NoError(t, os.WriteFile(lockedFile, []byte("{}"), 0o644))
	// refs.json is replaced, not rewritten: what stops that is its directory.
	os.Chmod(readonlyDir, 0o555)
	defer os.Chmod(readonlyDir, 0o755)

	b := NewBuilder(sBad)
	binPath := writeELF(t, dir)

	cfg := BuildConfig{
		Name:       "hello",
		BinaryPath: binPath,
		BurrowRun:  burrowRun(t),
	}

	_, err = b.Build(context.Background(), cfg)
	require.Error(t, err)
}

func TestCheckELF(t *testing.T) {
	t.Run("valid ELF header", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "elf")
		require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E', 'L', 'F', 0, 0, 0, 0}, 0o755))
		require.NoError(t, checkELF(p))
	})

	t.Run("invalid magic", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "notelf")
		require.NoError(t, os.WriteFile(p, []byte{0x00, 0x01, 0x02, 0x03}, 0o755))
		err := checkELF(p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "not an ELF binary")
	})

	t.Run("missing file", func(t *testing.T) {
		err := checkELF("/nonexistent/binary")
		require.Error(t, err)
	})

	t.Run("empty file", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "empty")
		require.NoError(t, os.WriteFile(p, []byte{}, 0o755))
		err := checkELF(p)
		require.Error(t, err)
	})

	t.Run("short file", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "short")
		require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E'}, 0o755))
		err := checkELF(p)
		require.Error(t, err)
	})
}

func TestContentUUIDDependsOnContentNotHostPaths(t *testing.T) {
	layout := func(lib string) BuildConfig {
		dir := t.TempDir()
		bin := writeELF(t, dir)
		libPath := filepath.Join(dir, "libx.so")
		require.NoError(t, os.WriteFile(libPath, []byte(lib), 0o644))
		return BuildConfig{
			BinaryPath: bin,
			PkgFiles:   []pkg.File{{HostPath: libPath, GuestPath: "lib/libx.so"}, {GuestPath: "data", IsDir: true}},
			Args:       []string{"--port", "8080"},
			Env:        map[string]string{"MODE": "prod"},
		}
	}
	a, err := ContentUUID(layout("v1"))
	require.NoError(t, err)
	require.Len(t, a, 32)
	b, err := ContentUUID(layout("v1"))
	require.NoError(t, err)
	require.Equal(t, a, b, "same contents in different host directories")

	c, err := ContentUUID(layout("v2"))
	require.NoError(t, err)
	require.NotEqual(t, a, c, "different file contents")

	cfg := layout("v1")
	cfg.Env["MODE"] = "dev"
	d, err := ContentUUID(cfg)
	require.NoError(t, err)
	require.NotEqual(t, a, d, "different environment")

	// [program] fork, user and cwd go into the disk: images that differ
	// only there get different UUIDs, and each setting counts.
	seen := map[string]string{a: "none"}
	for name, p := range map[string]Process{
		"fork": {Fork: 128}, "fork 256": {Fork: 256}, "user": {User: "999:999"}, "cwd": {Cwd: "/srv"},
	} {
		cfg := layout("v1")
		cfg.Process = p
		u, err := ContentUUID(cfg)
		require.NoError(t, err)
		require.NotContains(t, seen, u, "%s has the UUID of %s", name, seen[u])
		seen[u] = name
	}

}

func TestValidateBuildConfig(t *testing.T) {
	burrow := func(context.Context, ...string) *exec.Cmd { return nil }
	require.NoError(t, validateBuildConfig(BuildConfig{Name: "a", BinaryPath: "/b", BurrowRun: burrow}))
	require.ErrorContains(t, validateBuildConfig(BuildConfig{BinaryPath: "/b", BurrowRun: burrow}), "name")
	require.Error(t, validateBuildConfig(BuildConfig{Name: "a", BurrowRun: burrow}))
	require.ErrorContains(t, validateBuildConfig(BuildConfig{Name: "a", BinaryPath: "/b"}), "burrow")
}

// Two builds of the same input get the same file system UUID, and the time
// the build was asked to stamp.
func TestBuildPassesContentUUIDAndCreated(t *testing.T) {
	s := makeStore(t)
	var uuids []string
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for range 2 {
		f := &fakeBurrow{}
		m, err := NewBuilder(s).Build(context.Background(), BuildConfig{
			Name: "hello", BinaryPath: writeELF(t, t.TempDir()), BurrowRun: f.run(t), Created: fixed,
		})
		require.NoError(t, err)
		require.Equal(t, fixed, m.Created)
		line := strings.Join(f.args, " ")
		require.Contains(t, line, "--time 1767323045")
		i := strings.Index(line, "--uuid ")
		require.Positive(t, i)
		uuids = append(uuids, strings.Fields(line[i:])[1])
	}
	require.Equal(t, uuids[0], uuids[1], "two builds of the same input get the same UUID")
}

// Without SOURCE_DATE_EPOCH the build asks for no time. burrow writes the
// time it is given into the superblock and every inode, so stamping the time
// of the build gave each build of unchanged code a new disk digest (the
// macOS review of 0.1.0: five builds, five digests). burrow's command line,
// with the tree it reads, is everything its output depends on; it must not
// carry the clock.
func TestBuildWithoutATimeIsReproducible(t *testing.T) {
	s := makeStore(t)
	bin := writeELF(t, t.TempDir())
	var lines []string
	for range 2 {
		f := &fakeBurrow{}
		m, err := NewBuilder(s).Build(context.Background(), BuildConfig{
			Name: "hello", BinaryPath: bin, BurrowRun: f.run(t),
		})
		require.NoError(t, err)
		require.False(t, m.Created.IsZero(), "the manifest still says when the image was built")
		// Skip the image and the staging directory: temporary paths whose
		// names burrow does not record.
		lines = append(lines, strings.Join(f.args[4:], " "))
	}
	require.Contains(t, lines[0], "--time 315532800", "files are stamped 1980-01-01, not the time of the build")
	require.Equal(t, lines[0], lines[1], "two builds of the same input ask burrow for the same image")
}

func TestResolvConfIsTheSameOnEveryHost(t *testing.T) {
	// Baked into every image: it must not depend on the build host, or the
	// same app would produce different (and non-portable) images.
	cfg := BuildConfig{}
	cleanup, err := injectResolvConf(&cfg)
	require.NoError(t, err)
	defer cleanup()
	require.Len(t, cfg.PkgFiles, 1)
	data, err := os.ReadFile(cfg.PkgFiles[0].HostPath)
	require.NoError(t, err)
	require.Equal(t, "nameserver 10.53.0.53\nnameserver 10.0.2.3\noptions timeout:1\n", string(data))

	// A package that ships its own resolv.conf keeps it.
	own := BuildConfig{PkgFiles: []pkg.File{{HostPath: "/x/resolv.conf", GuestPath: "/etc/resolv.conf"}}}
	cleanup2, err := injectResolvConf(&own)
	require.NoError(t, err)
	defer cleanup2()
	require.Len(t, own.PkgFiles, 1)
}

// Programs look their user up and stop when they cannot (the review of 0.1.0
// found 11 ops packages that did: Go's os/user in influxdb and dolt, thttpd
// -u root, wasmer looking for its home). Every image gets the /etc/passwd ops
// gives its images, root alone, and a program run as root gets HOME.
func TestInjectUserFiles(t *testing.T) {
	read := func(t *testing.T, cfg BuildConfig, guest string) string {
		t.Helper()
		for _, f := range cfg.PkgFiles {
			if f.GuestPath == guest {
				data, err := os.ReadFile(f.HostPath)
				require.NoError(t, err)
				return string(data)
			}
		}
		return ""
	}

	cfg := BuildConfig{Env: map[string]string{"LANG": "C"}}
	cleanup, err := injectUserFiles(&cfg)
	require.NoError(t, err)
	require.Equal(t, "root:x:0:0:root:/root:/bin/nobash\n", read(t, cfg, "etc/passwd"))
	require.Equal(t, "root:x:0:\n", read(t, cfg, "etc/group"))
	require.Equal(t, map[string]string{"LANG": "C", "HOME": "/root"}, cfg.Env)
	require.Contains(t, cfg.PkgFiles, pkg.File{GuestPath: "root", IsDir: true})
	cleanup()
	for _, f := range cfg.PkgFiles {
		if f.HostPath != "" {
			require.NoFileExists(t, f.HostPath, "the temporary files are removed")
		}
	}

	// What a package or the build sets is kept.
	own := BuildConfig{
		Env:      map[string]string{"HOME": "/"},
		PkgFiles: []pkg.File{{HostPath: "/x/passwd", GuestPath: "/etc/passwd"}, {HostPath: "/x/group", GuestPath: "etc/group"}},
	}
	cleanup, err = injectUserFiles(&own)
	require.NoError(t, err)
	defer cleanup()
	require.Len(t, own.PkgFiles, 2, "no root directory either: HOME is not /root")
	require.Equal(t, "/", own.Env["HOME"])

	// A program run as another user gets no HOME it could not write to.
	user := BuildConfig{Process: Process{User: "999:999"}}
	cleanup, err = injectUserFiles(&user)
	require.NoError(t, err)
	defer cleanup()
	require.NotContains(t, user.Env, "HOME")
	require.True(t, runsAsRoot(Process{User: "0:0"}))
	require.True(t, runsAsRoot(Process{User: "00:5"}))
	require.False(t, runsAsRoot(Process{User: "10:0"}))
}

// eyberg/opencloud ships no /etc/passwd and keeps its configuration in
// /home/eyberg: with HOME=/root it did not start. A package's own users, the
// home it ships and the HOME its manifest sets win over /root.
func TestInjectUserFiles_PackageHome(t *testing.T) {
	read := func(t *testing.T, cfg BuildConfig, guest string) string {
		t.Helper()
		f, ok := guestFile(cfg.PkgFiles, guest)
		require.True(t, ok, guest)
		data, err := os.ReadFile(f.HostPath)
		require.NoError(t, err)
		return string(data)
	}
	writePasswd := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "passwd")
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		return p
	}
	opencloud := []pkg.File{
		{HostPath: "/x/opencloud", GuestPath: "opencloud"},
		{HostPath: "/x/opencloud.yaml", GuestPath: "etc/opencloud/opencloud.yaml"},
		{HostPath: "/x/cfg", GuestPath: "home/eyberg/.opencloud/config/opencloud.yaml"},
		{GuestPath: "home/eyberg/.opencloud/nats", IsDir: true},
	}

	t.Run("the one home the package ships", func(t *testing.T) {
		cfg := BuildConfig{Env: map[string]string{"STORAGE_USERS_DRIVER": "decomposed"}, PkgFiles: append([]pkg.File{}, opencloud...)}
		cleanup, err := injectUserFiles(&cfg)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/home/eyberg", cfg.Env["HOME"])
		require.Equal(t, "root:x:0:0:root:/home/eyberg:/bin/nobash\n", read(t, cfg, "etc/passwd"), "getpwuid agrees with HOME")
		require.NotContains(t, cfg.PkgFiles, pkg.File{GuestPath: "root", IsDir: true})
	})

	t.Run("the manifest's HOME wins", func(t *testing.T) {
		cfg := BuildConfig{Env: map[string]string{"HOME": "/data"}, PkgFiles: append([]pkg.File{}, opencloud...)}
		cleanup, err := injectUserFiles(&cfg)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/data", cfg.Env["HOME"])
	})

	t.Run("more than one home is /root", func(t *testing.T) {
		cfg := BuildConfig{PkgFiles: append(append([]pkg.File{}, opencloud...), pkg.File{GuestPath: "home/other", IsDir: true})}
		cleanup, err := injectUserFiles(&cfg)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/root", cfg.Env["HOME"])
		require.Contains(t, cfg.PkgFiles, pkg.File{GuestPath: "root", IsDir: true})
	})

	t.Run("a file in /home is no home", func(t *testing.T) {
		cfg := BuildConfig{PkgFiles: []pkg.File{{HostPath: "/x/motd", GuestPath: "home/motd"}}}
		cleanup, err := injectUserFiles(&cfg)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/root", cfg.Env["HOME"])
	})

	t.Run("the package's passwd is kept and read", func(t *testing.T) {
		host := writePasswd(t, "# users\nroot:x:0:0:root:/var/root:/bin/sh\napp:x:999:999::/srv/app:/bin/false\n")
		files := append(append([]pkg.File{}, opencloud...), pkg.File{HostPath: host, GuestPath: "etc/passwd"})

		root := BuildConfig{PkgFiles: append([]pkg.File{}, files...)}
		cleanup, err := injectUserFiles(&root)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/var/root", root.Env["HOME"], "root's entry, not /home/eyberg")
		require.Equal(t, host, func() string { f, _ := guestFile(root.PkgFiles, "etc/passwd"); return f.HostPath }(), "not replaced")
		require.Contains(t, root.PkgFiles, pkg.File{GuestPath: "var/root", IsDir: true})

		app := BuildConfig{Process: Process{User: "999:999"}, PkgFiles: append([]pkg.File{}, files...)}
		cleanup, err = injectUserFiles(&app)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/srv/app", app.Env["HOME"], "the entry of the user the program runs as")
		require.NotContains(t, app.PkgFiles, pkg.File{GuestPath: "srv/app", IsDir: true})

		nobody := BuildConfig{Process: Process{User: "500:500"}, PkgFiles: append([]pkg.File{}, files...)}
		cleanup, err = injectUserFiles(&nobody)
		require.NoError(t, err)
		defer cleanup()
		require.NotContains(t, nobody.Env, "HOME")
	})

	t.Run("a passwd with no usable root entry falls back", func(t *testing.T) {
		host := writePasswd(t, "root:x:0:0:root:relative:/bin/sh\n")
		cfg := BuildConfig{PkgFiles: append(append([]pkg.File{}, opencloud...), pkg.File{HostPath: host, GuestPath: "etc/passwd"})}
		cleanup, err := injectUserFiles(&cfg)
		require.NoError(t, err)
		defer cleanup()
		require.Equal(t, "/home/eyberg", cfg.Env["HOME"])
	})
}
