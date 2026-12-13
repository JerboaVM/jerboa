package pkg

import (
	"debug/elf"
	"testing"

	"github.com/stretchr/testify/require"
)

// elfVariant returns syntheticELF for machine with its e_type and EI_OSABI
// replaced.
func elfVariant(machine elf.Machine, typ elf.Type, abi elf.OSABI) string {
	b := syntheticELF(machine, "", nil, "")
	b[7] = byte(abi)
	b[16] = byte(typ)
	return string(b)
}

// Runtimes carry ELF files the program never loads: eyberg/elixir and ruby
// ship the .o files of their native extensions, jruby, cloudbeaver and
// wildfly the native libraries of every platform (FreeBSD and arm64 among
// them). The review of 0.1.0 found 12 packages refused for that. They are
// data to the guest and must not stop the build of the platform they were
// published for.
func TestOpsStore_VerifiedFiles_AcceptsForeignELFBesideNative(t *testing.T) {
	store, err := NewOpsStore(t.TempDir())
	require.NoError(t, err)
	writeOpsArchive(t, store, tarGz(t,
		opsDir("nano-web_0.1.7/"),
		regular("nano-web_0.1.7/package.manifest", `{"Program":"nano-web_0.1.7/nano-web","Version":"0.1.7"}`),
		opsExec("nano-web_0.1.7/nano-web", elfVariant(elf.EM_X86_64, elf.ET_EXEC, elf.ELFOSABI_NONE)),
		regular("nano-web_0.1.7/sysroot/usr/local/lib/erlang/lib/crypto-4.7/priv/obj/aead.o", elfVariant(elf.EM_X86_64, elf.ET_REL, elf.ELFOSABI_NONE)),
		regular("nano-web_0.1.7/sysroot/lib/jni/aarch64-FreeBSD/libjffi-1.2.so", elfVariant(elf.EM_AARCH64, elf.ET_DYN, elf.ELFOSABI_FREEBSD)),
		regular("nano-web_0.1.7/sysroot/server/com/sun/jna/freebsd-aarch64/libjnidispatch.so", elfVariant(elf.EM_AARCH64, elf.ET_DYN, elf.ELFOSABI_NONE)),
	))
	require.NoError(t, store.Extract("radiosilence", "nano-web", "0.1.7"))

	files, _, err := store.VerifiedFiles("radiosilence", "nano-web", "0.1.7", "linux/amd64", "")
	require.NoError(t, err)
	require.Len(t, files, 4, "the foreign files stay in the image, as ops leaves them")
}

// A package whose ELF files are all for another platform is the wrong package,
// and is still refused.
func TestValidateFiles_RefusesPackageWithOnlyForeignELF(t *testing.T) {
	root := t.TempDir()
	arm := putFixture(t, root, "arm", []byte(elfVariant(elf.EM_AARCH64, elf.ET_DYN, elf.ELFOSABI_NONE)))
	obj := putFixture(t, root, "obj.o", []byte(elfVariant(elf.EM_X86_64, elf.ET_REL, elf.ELFOSABI_NONE)))
	readme := putFixture(t, root, "README", []byte("text"))

	err := ValidateFiles([]File{{HostPath: readme, GuestPath: "README"}, {HostPath: arm, GuestPath: "lib/libx.so"}}, "linux/amd64")
	require.ErrorIs(t, err, ErrPlatformMismatch)
	require.ErrorContains(t, err, "/lib/libx.so")

	err = ValidateFiles([]File{{HostPath: obj, GuestPath: "obj.o"}}, "linux/amd64")
	require.ErrorIs(t, err, ErrPlatformMismatch)
	require.ErrorContains(t, err, "not executable or a shared library")

	// Files that are not ELF at all say nothing about the platform.
	require.NoError(t, ValidateFiles([]File{{HostPath: readme, GuestPath: "README"}}, "linux/amd64"))
}

// A file that starts like an ELF but does not parse is corrupt, not data for
// another platform: it fails the build even next to native ELF files.
func TestValidateFiles_RefusesCorruptELF(t *testing.T) {
	root := t.TempDir()
	native := putFixture(t, root, "app", []byte(elfVariant(elf.EM_X86_64, elf.ET_EXEC, elf.ELFOSABI_NONE)))
	corrupt := putFixture(t, root, "lib.so", []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0})
	err := ValidateFiles([]File{{HostPath: native, GuestPath: "app"}, {HostPath: corrupt, GuestPath: "lib/lib.so"}}, "linux/amd64")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrPlatformMismatch)
	require.ErrorContains(t, err, "/lib/lib.so")
}
