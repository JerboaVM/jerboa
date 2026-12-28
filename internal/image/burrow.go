package image

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/imageconfig"
)

// BurrowFunc returns the command that runs the burrow tool with args. It is
// how an image for the Rust kernel is made: `burrow mkfs` writes a Burrow
// file system from a directory and the manifest that says what to run.
type BurrowFunc func(ctx context.Context, args ...string) *exec.Cmd

// burrowSlack is the room an image for the Rust kernel has beyond what it
// holds, when the build asks for no disk size: a program writes its
// temporary files and logs to its root, and a Burrow file system does not
// grow with the disk the daemon extends.
const burrowSlack = 64 << 20

// programGuestPath is where the program lives in the image, without the
// leading slash: ProgramPath cleaned, or "program".
func programGuestPath(cfg BuildConfig) string {
	if cfg.ProgramPath != "" {
		// A path that cleans to the root names no file: the flat layout is
		// used instead. path.Clean, not filepath.Clean: guest paths are
		// slash-separated on every host.
		if cleaned := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(cfg.ProgramPath)), "/"); cleaned != "" {
			return cleaned
		}
	}
	return "program"
}

// unstampedFileTime is the time stamp of every file, and of the file system
// itself, in an image built without a time (no SOURCE_DATE_EPOCH). burrow
// writes the stamp into the superblock and every inode, so stamping the time
// of the build made each build of unchanged input a new image digest; with
// the content-derived UUID, a fixed stamp makes the disk a function of what
// it holds. 1980-01-01 is the earliest time a ZIP archive can record, so a
// program that archives its own files does not trip over it.
var unstampedFileTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// fileTime is the time burrow stamps on an image asked to be stamped t.
func fileTime(t time.Time) time.Time {
	if t.IsZero() {
		return unstampedFileTime
	}
	return t.UTC()
}

// burrowArgs is the `burrow mkfs` command line for cfg, the tree at from and
// the image at img, size bytes long.
func burrowArgs(cfg BuildConfig, img, from string, size int64) []string {
	args := []string{
		"mkfs", img,
		"--from", from,
		"--size", strconv.FormatInt(size, 10),
		"--program", "/" + programGuestPath(cfg),
		"--time", strconv.FormatInt(fileTime(cfg.Created).Unix(), 10),
	}
	if cfg.UUID != "" {
		args = append(args, "--uuid", cfg.UUID)
	}
	if cfg.Entrypoint != "" {
		args = append(args, "--arg", "/"+filepath.ToSlash(cfg.Entrypoint))
	}
	for _, a := range cfg.Args {
		args = append(args, "--arg", a)
	}
	keys := make([]string, 0, len(cfg.Env))
	for k := range cfg.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--env", k+"="+cfg.Env[k])
	}
	return append(args, cfg.Process.burrowArgs()...)
}

// stagedDirMode records a directory inside the staging tree whose POSIX mode
// (including restrictive modes such as 0555) is applied after all overlay files
// and templates have been placed.
type stagedDirMode struct {
	path string
	mode os.FileMode
}

// stageTree lays out under dir what the image holds: an optional extracted
// base tree first (preserving files, modes, directories, symlinks and hard
// links), then every package/overlay file at its guest path, and finally the
// program when BinaryPath is set so it wins over any base or package file at
// the same path. It returns the bytes the files hold and directory modes to
// apply once staging finishes.
func stageTree(cfg BuildConfig, dir string) (int64, []stagedDirMode, error) {
	var total int64
	var dirModes []stagedDirMode
	if cfg.BaseDir != "" {
		baseBytes, baseDirs, err := stageBaseDir(cfg.BaseDir, dir)
		if err != nil {
			return 0, nil, err
		}
		total += baseBytes
		dirModes = append(dirModes, baseDirs...)
	}
	place := func(host, guest string, isDir bool, mode os.FileMode) error {
		rel := path.Clean("/" + filepath.ToSlash(guest))
		if rel == "/" {
			return fmt.Errorf("stage %s: names the root", guest)
		}
		if isDir {
			if _, err := ensureDirInRoot(dir, rel); err != nil {
				return fmt.Errorf("stage %s: %w", guest, err)
			}
			return nil
		}
		parent, base, err := resolveParentInRoot(dir, rel, true)
		if err != nil {
			return fmt.Errorf("stage %s: %w", guest, err)
		}
		dst := filepath.Join(parent, base)
		n, err := stageFile(host, dst, mode)
		if err != nil {
			return fmt.Errorf("stage %s: %w", guest, err)
		}
		total += n
		return nil
	}
	for _, f := range cfg.PkgFiles {
		guest := f.GuestPath
		if guest == "" {
			guest = filepath.Base(f.HostPath)
		}
		if err := place(f.HostPath, guest, f.IsDir, f.Mode.Perm()); err != nil {
			return 0, nil, err
		}
	}
	if cfg.BinaryPath != "" {
		if err := place(cfg.BinaryPath, programGuestPath(cfg), false, 0o755); err != nil {
			return 0, nil, err
		}
	}
	// The kernel starts the program in its working directory, which burrow
	// requires to be in the image: it is made, empty, when nothing put it
	// there (as Docker's WORKDIR does).
	if cfg.Process.Cwd != "" && cfg.Process.Cwd != "/" {
		if err := place("", cfg.Process.Cwd, true, 0); err != nil {
			return 0, nil, err
		}
	}
	return total, dirModes, nil
}

// stageBaseDir copies an extracted base image filesystem tree from srcRoot
// into dstRoot without following symbolic links, preserving regular file
// contents and modes, symbolic links, hard links and directory permissions.
func stageBaseDir(srcRoot, dstRoot string) (int64, []stagedDirMode, error) {
	var total int64
	var dirModes []stagedDirMode
	hardlinks := map[hardlinkID]string{}
	var walk func(srcDir, dstDir string) error
	walk = func(srcDir, dstDir string) error {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return fmt.Errorf("stage base %s: %w", srcDir, err)
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name()
		})
		for _, de := range entries {
			name := de.Name()
			src := filepath.Join(srcDir, name)
			dst := filepath.Join(dstDir, name)
			info, err := os.Lstat(src)
			if err != nil {
				return fmt.Errorf("stage base %s: %w", name, err)
			}
			mode := info.Mode()
			switch {
			case mode&os.ModeSymlink != 0:
				target, err := os.Readlink(src)
				if err != nil {
					return fmt.Errorf("stage base readlink %s: %w", name, err)
				}
				if err := os.Symlink(target, dst); err != nil {
					return fmt.Errorf("stage base symlink %s: %w", name, err)
				}
			case mode.IsDir():
				if err := os.Mkdir(dst, 0o755); err != nil {
					return fmt.Errorf("stage base mkdir %s: %w", name, err)
				}
				dirModes = append(dirModes, stagedDirMode{
					path: dst,
					mode: goModeFromPOSIX(posixMode(info)),
				})
				if err := walk(src, dst); err != nil {
					return err
				}
			case mode.IsRegular():
				if id, ok := fileHardlinkID(info); ok {
					if first, seen := hardlinks[id]; seen {
						if err := os.Link(first, dst); err != nil {
							return fmt.Errorf("stage base hardlink %s: %w", name, err)
						}
						continue
					}
					hardlinks[id] = dst
				}
				n, err := stageFile(src, dst, goModeFromPOSIX(posixMode(info)))
				if err != nil {
					return fmt.Errorf("stage base %s: %w", name, err)
				}
				total += n
			}
		}
		return nil
	}
	if err := walk(srcRoot, dstRoot); err != nil {
		return 0, nil, err
	}
	return total, dirModes, nil
}

// stageFile copies src to dst, replacing dst. The mode is src's permission
// bits, or mode when it is not zero. It returns the bytes copied.
func stageFile(src, dst string, mode os.FileMode) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", src, err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", src)
	}
	if mode == 0 {
		mode = info.Mode().Perm()
	}
	// A program file packaged twice is replaced, not appended to.
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return 0, fmt.Errorf("replace %s: %w", dst, err)
	}
	// Create owner-writable first so restrictive modes (e.g. 0444) do not
	// interfere with writing, then apply the exact mode bits after closing.
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", dst, err)
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}
	// The umask may have taken bits the file must keep.
	if err := os.Chmod(dst, mode); err != nil {
		return 0, fmt.Errorf("chmod %s: %w", dst, err)
	}
	return n, nil
}

// buildBurrow writes the image for the Rust kernel at img: the tree staged
// in a temporary directory, then `burrow mkfs`. The directory is removed on
// every path.
func buildBurrow(ctx context.Context, cfg BuildConfig, img string, minDisk int64) error {
	if cfg.BaseTar != "" {
		return buildBurrowFromTar(ctx, cfg, img, minDisk)
	}
	dir, err := os.MkdirTemp("", "jerboa-burrow-*")
	if err != nil {
		return fmt.Errorf("stage image tree: %w", err)
	}
	defer func() { _ = RemoveTree(dir) }()
	held, dirModes, err := stageTree(cfg, dir)
	if err != nil {
		return err
	}
	if cfg.Templates != nil {
		warnings, err := imageconfig.Stage(dir, cfg.Templates)
		if err != nil {
			return err
		}
		if cfg.Warn != nil {
			for _, w := range warnings {
				cfg.Warn(w)
			}
		}
	}
	// Apply base directory permissions deepest-first so restrictive modes
	// (such as 0555) do not block placing overlay files or templates inside.
	for i := len(dirModes) - 1; i >= 0; i-- {
		if err := os.Chmod(dirModes[i].path, dirModes[i].mode); err != nil {
			return fmt.Errorf("stage directory mode: %w", err)
		}
	}
	// Room for what the files hold, their metadata and what the program
	// writes; at least the disk size the build asked for.
	size := held + held/4 + burrowSlack
	if minDisk > size {
		size = minDisk
	}
	// A whole number of MiB, as burrow lays out the image.
	size = (size + 1<<20 - 1) &^ (1<<20 - 1)
	return runBurrowBuild(ctx, cfg, burrowArgs(cfg, img, dir, size))
}

func runBurrowBuild(ctx context.Context, cfg BuildConfig, args []string) error {
	cmd := cfg.BurrowRun(ctx, args...)
	out := cfg.Output
	if out == nil {
		out = os.Stderr
	}
	said := &boundedBuffer{max: burrowSaidMax}
	// One writer for both: exec then copies them in one goroutine, and the
	// buffer is never written from two at once.
	both := io.MultiWriter(out, said)
	cmd.Stdout = both
	cmd.Stderr = both
	err := cmd.Run()
	// burrow says what went wrong, and what it warns of, in lines that
	// start with its name.
	var told []string
	for _, line := range strings.Split(said.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "burrow: "); ok {
			told = append(told, rest)
		}
	}
	if err != nil {
		if len(told) > 0 {
			return fmt.Errorf("burrow mkfs: %s: %w", strings.Join(told, "; "), err)
		}
		return fmt.Errorf("burrow mkfs: %w", err)
	}
	if cfg.Warn != nil {
		for _, w := range told {
			cfg.Warn(w)
		}
	}
	return nil
}

// burrowSaidMax bounds what is kept of burrow's output: its errors and
// warnings are a few lines.
const burrowSaidMax = 64 << 10

// boundedBuffer keeps the first max bytes written to it and drops the rest.
type boundedBuffer struct {
	buf strings.Builder
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }
