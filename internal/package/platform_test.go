package pkg

import (
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestELFPlatformExplainsHostExecutables(t *testing.T) {
	root := t.TempDir()
	for name, tc := range map[string]struct {
		data   []byte
		format string
	}{
		"macho":     {[]byte{0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0x00, 0x00, 0x01}, "macOS Mach-O"},
		"universal": {[]byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x02}, "macOS Mach-O"},
		"pe":        {[]byte{'M', 'Z', 0x90, 0x00}, "Windows PE"},
	} {
		p := putFixture(t, root, name, tc.data)
		_, err := ELFPlatform(p)
		require.ErrorContains(t, err, "is a "+tc.format+" executable, not a Linux ELF binary")
		require.ErrorContains(t, err, "GOOS=linux")
		_, err = ValidateImage(p, "program", nil, "linux/arm64")
		require.ErrorContains(t, err, tc.format)
	}
}

// syntheticELF builds parsable ELF headers and dynamic sections on every host.
func syntheticELF(machine elf.Machine, interp string, needed []string, runpath string) []byte {
	return syntheticSharedELF(machine, interp, needed, runpath, "")
}

// syntheticSharedELF is syntheticELF with a DT_SONAME, when soname is set.
func syntheticSharedELF(machine elf.Machine, interp string, needed []string, runpath, soname string) []byte {
	b := make([]byte, 2048)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	put16 := func(off int, v uint16) { binary.LittleEndian.PutUint16(b[off:], v) }
	put32 := func(off int, v uint32) { binary.LittleEndian.PutUint32(b[off:], v) }
	put64 := func(off int, v uint64) { binary.LittleEndian.PutUint64(b[off:], v) }
	put16(16, 2)
	put16(18, uint16(machine))
	put32(20, 1)
	put64(32, 64)
	put64(40, 128)
	put16(52, 64)
	put16(54, 56)
	put16(58, 64)
	put16(60, 3)
	if interp != "" {
		put16(56, 1)
		put32(64, uint32(elf.PT_INTERP))
		put64(72, 400)
		put64(96, uint64(len(interp)+1))
		copy(b[400:], interp)
	}
	// section 1 strings at 512, section 2 dynamic at 1024, linked to strings.
	put32(196, uint32(elf.SHT_STRTAB))
	put64(216, 512)
	strings := []byte{0}
	dyn := []uint64{}
	add := func(tag elf.DynTag, s string) {
		dyn = append(dyn, uint64(tag), uint64(len(strings)))
		strings = append(strings, []byte(s)...)
		strings = append(strings, 0)
	}
	for _, s := range needed {
		add(elf.DT_NEEDED, s)
	}
	if runpath != "" {
		add(elf.DT_RUNPATH, runpath)
	}
	if soname != "" {
		add(elf.DT_SONAME, soname)
	}
	dyn = append(dyn, 0, 0)
	put64(224, uint64(len(strings)))
	copy(b[512:], strings)
	put32(260, uint32(elf.SHT_DYNAMIC))
	put64(280, 1024)
	put64(288, uint64(len(dyn)*8))
	put32(296, 1)
	put64(312, 16)
	for i, v := range dyn {
		put64(1024+i*8, v)
	}
	return b
}
func putFixture(t *testing.T, root, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0755))
	require.NoError(t, os.WriteFile(p, data, 0755))
	return p
}

func TestRejectFormatCollisionAndEscapingSymlink(t *testing.T) {
	root := t.TempDir()
	bin := putFixture(t, root, "bin", syntheticELF(elf.EM_AARCH64, "", nil, ""))
	for _, data := range [][]byte{{0xcf, 0xfa, 0xed, 0xfe}, func() []byte { b := syntheticELF(elf.EM_AARCH64, "", nil, ""); b[4] = 1; return b }()} {
		p := putFixture(t, root, "bad", data)
		_, err := ELFPlatform(p)
		require.Error(t, err)
	}
	_, err := ValidateImage(bin, "program", nil, "linux/amd64")
	require.Error(t, err)
	other := putFixture(t, root, "other", []byte("different"))
	require.Error(t, ValidateFiles([]File{{HostPath: bin, GuestPath: "x"}, {HostPath: other, GuestPath: "x"}}, "linux/arm64"))
	require.Error(t, ValidateFiles([]File{{HostPath: bin, GuestPath: "x"}, {HostPath: other, GuestPath: "x/y"}}, "linux/arm64"))
	sysroot := filepath.Join(root, "sysroot")
	require.NoError(t, os.Mkdir(sysroot, 0755))
	require.NoError(t, os.Symlink(bin, filepath.Join(sysroot, "escape")))
	c := &containerFS{root: sysroot, index: map[string]cfsEntry{}, hosts: map[string]string{}}
	_, err = c.resolve("/escape")
	require.Error(t, err)
}

// A project that ships its own README.md on top of a base layer carrying one
// must still build: the project's copy wins and the lower entry is dropped.
func TestContextFileShadowsPackageFileAtSamePath(t *testing.T) {
	root := t.TempDir()
	pkgReadme := putFixture(t, root, "pkg/README.md", []byte("package docs"))
	srcReadme := putFixture(t, root, "src/README.md", []byte("project docs"))
	files := []File{
		{HostPath: pkgReadme, GuestPath: "README.md"},
		{HostPath: srcReadme, GuestPath: "README.md", FromContext: true},
	}
	require.ErrorContains(t, ValidateFiles(files, "linux/arm64"), "different content collides at /README.md")

	resolved := ApplyContextPrecedence(files)
	require.Len(t, resolved, 1)
	require.Equal(t, srcReadme, resolved[0].HostPath)
	require.NoError(t, ValidateFiles(resolved, "linux/arm64"))
}

func TestContextPrecedenceLeavesGenuineCollisions(t *testing.T) {
	root := t.TempDir()
	one := putFixture(t, root, "one/conf", []byte("one"))
	two := putFixture(t, root, "two/conf", []byte("two"))
	other := putFixture(t, root, "one/other", []byte("other"))

	// Two packages at one path: no precedence to apply, so the collision stands.
	pkgs := []File{{HostPath: one, GuestPath: "conf"}, {HostPath: two, GuestPath: "conf"}}
	require.Equal(t, pkgs, ApplyContextPrecedence(pkgs))
	require.ErrorContains(t, ValidateFiles(pkgs, "linux/arm64"), "different content collides at /conf")

	// Two context files at one path: likewise the caller's own conflict.
	ctx := []File{
		{HostPath: one, GuestPath: "conf", FromContext: true},
		{HostPath: two, GuestPath: "conf", FromContext: true},
	}
	require.Equal(t, ctx, ApplyContextPrecedence(ctx))
	require.ErrorContains(t, ValidateFiles(ctx, "linux/arm64"), "different content collides at /conf")

	// Shadowing is per guest path: untouched package files and the directory
	// entries that mkfs needs all survive, in order.
	mixed := []File{
		{HostPath: one, GuestPath: "conf"},
		{HostPath: other, GuestPath: "other"},
		{GuestPath: "db", IsDir: true},
		{HostPath: two, GuestPath: "./conf", FromContext: true},
	}
	resolved := ApplyContextPrecedence(mixed)
	require.Equal(t, []File{mixed[1], mixed[2], mixed[3]}, resolved)
	require.NoError(t, ValidateFiles(resolved, "linux/arm64"))
}

// Guest paths default to the host basename, and that is the path shadowing has
// to compare on — the ops store maps a package's top-level files that way.
func TestContextPrecedenceUsesEffectiveGuestPath(t *testing.T) {
	root := t.TempDir()
	pkgReadme := putFixture(t, root, "pkg/README.md", []byte("package docs"))
	srcReadme := putFixture(t, root, "src/README.md", []byte("project docs"))
	resolved := ApplyContextPrecedence([]File{
		{HostPath: pkgReadme},
		{HostPath: srcReadme, GuestPath: "/README.md", FromContext: true},
	})
	require.Len(t, resolved, 1)
	require.Equal(t, srcReadme, resolved[0].HostPath)
}


