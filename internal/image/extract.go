package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ErrExtractUnsupported is returned on hosts where the pinned burrow tool
// cannot extract an image filesystem yet (Windows, until burrow supports tar
// export/import).
var ErrExtractUnsupported = errors.New("extracting image filesystems is not yet supported on this platform: burrow dump requires Unix until burrow adds tar export")

// maxKernelManifestBytes caps what ReadKernelManifest reads from
// `burrow manifest --json`. A Burrow manifest fits in 4 KiB; 256 KiB leaves
// ample room while bounding memory against misbehaving tools.
const maxKernelManifestBytes = 256 << 10

// maxSymlinkHops matches POSIX SYMLOOP_MAX and burrow::follow's limit (40).
const maxSymlinkHops = 40

// KernelUser is the numeric UID:GID recorded in a Burrow image manifest.
type KernelUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// KernelManifest is what a Burrow disk image says it runs and how, as
// reported by `burrow manifest IMAGE --json`.
type KernelManifest struct {
	Program string      `json:"program"`
	Args    []string    `json:"args"`
	Env     []string    `json:"env"`
	Cwd     string      `json:"cwd"`
	User    *KernelUser `json:"user"`
	Fork    *int        `json:"fork"`
}

// Process converts the manifest's user, working directory and fork capability
// into the Process settings used by BuildConfig.
func (km KernelManifest) Process() Process {
	var p Process
	if km.User != nil {
		p.User = fmt.Sprintf("%d:%d", km.User.UID, km.User.GID)
	}
	p.Cwd = km.Cwd
	if km.Fork != nil {
		p.Fork = *km.Fork
	}
	return p
}

// EnvMap parses km.Env ("KEY=VALUE" entries) into a map. Later entries win
// if a key is repeated, matching POSIX environment precedence.
func (km KernelManifest) EnvMap() (map[string]string, error) {
	if len(km.Env) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(km.Env))
	for _, pair := range km.Env {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" || strings.ContainsRune(k, 0) || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("manifest env: invalid entry %q", pair)
		}
		out[k] = v
	}
	return out, nil
}

// Validate checks that km holds values Jerboa and the kernel can accept.
func (km KernelManifest) Validate() error {
	if km.Program != "" {
		if !strings.HasPrefix(km.Program, "/") || strings.ContainsRune(km.Program, 0) {
			return fmt.Errorf("manifest program: must be an absolute path without NUL, got %q", km.Program)
		}
	}
	for _, a := range km.Args {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("manifest args: argument contains NUL")
		}
	}
	if _, err := km.EnvMap(); err != nil {
		return err
	}
	if err := km.Process().Validate(); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	return nil
}

// ReadKernelManifest reads the in-disk manifest of diskPath using
// `burrow manifest <diskPath> --json`. Works on all platforms where burrow
// runs (macOS, Linux and Windows).
func ReadKernelManifest(ctx context.Context, run BurrowFunc, diskPath string) (KernelManifest, error) {
	if run == nil {
		return KernelManifest{}, fmt.Errorf("read manifest: burrow tool is required")
	}
	if diskPath == "" {
		return KernelManifest{}, fmt.Errorf("read manifest: disk path is required")
	}
	cmd := run(ctx, "manifest", diskPath, "--json")
	stdout := &limitedCollector{max: maxKernelManifestBytes}
	stderr := &boundedBuffer{max: burrowSaidMax}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if msg := burrowMessages(stderr.String()); msg != "" {
			return KernelManifest{}, fmt.Errorf("burrow manifest: %s: %w", msg, err)
		}
		return KernelManifest{}, fmt.Errorf("burrow manifest: %w", err)
	}
	if stdout.overflow {
		return KernelManifest{}, fmt.Errorf("burrow manifest: output exceeds %d bytes", maxKernelManifestBytes)
	}
	var km KernelManifest
	if err := json.Unmarshal(stdout.bytes(), &km); err != nil {
		return KernelManifest{}, fmt.Errorf("parse burrow manifest: %w", err)
	}
	if err := km.Validate(); err != nil {
		return KernelManifest{}, err
	}
	return km, nil
}

// Extracted holds the filesystem tree and kernel manifest extracted from a
// Burrow disk image. Call Close when finished to remove temporary directories
// safely (including read-only directories written by burrow dump).
type Extracted struct {
	Dir            string
	KernelManifest KernelManifest
	ownsDir        bool
}

// Close removes Dir if it was created by ExtractTemp. Safe to call multiple
// times or on a nil receiver.
func (e *Extracted) Close() error {
	if e == nil || !e.ownsDir || e.Dir == "" {
		return nil
	}
	dir := e.Dir
	e.Dir = ""
	e.ownsDir = false
	return RemoveTree(dir)
}

// Extract reads the kernel manifest of diskPath and dumps its filesystem tree
// into dstDir (which must be empty or not yet exist).
func Extract(ctx context.Context, run BurrowFunc, diskPath, dstDir string) (*Extracted, error) {
	if run == nil {
		return nil, fmt.Errorf("extract image: burrow tool is required")
	}
	if diskPath == "" {
		return nil, fmt.Errorf("extract image: disk path is required")
	}
	if dstDir == "" {
		return nil, fmt.Errorf("extract image: destination directory is required")
	}
	if runtime.GOOS == "windows" {
		return nil, fmt.Errorf("extract image %s: %w", diskPath, ErrExtractUnsupported)
	}
	existed := false
	if entries, err := os.ReadDir(dstDir); err == nil {
		existed = true
		if len(entries) > 0 {
			return nil, fmt.Errorf("extract image: destination directory %s is not empty", dstDir)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("extract image: check destination %s: %w", dstDir, err)
	}
	km, err := ReadKernelManifest(ctx, run, diskPath)
	if err != nil {
		return nil, fmt.Errorf("extract image: %w", err)
	}
	cmd := run(ctx, "dump", diskPath, dstDir)
	said := &boundedBuffer{max: burrowSaidMax}
	cmd.Stdout = io.Discard
	cmd.Stderr = said
	if err := cmd.Run(); err != nil {
		// Remove any partial tree left behind by a failed dump.
		if !existed {
			_ = RemoveTree(dstDir)
		} else if partial, rerr := os.ReadDir(dstDir); rerr == nil {
			for _, p := range partial {
				_ = RemoveTree(filepath.Join(dstDir, p.Name()))
			}
		}
		if msg := burrowMessages(said.String()); msg != "" {
			return nil, fmt.Errorf("burrow dump: %s: %w", msg, err)
		}
		return nil, fmt.Errorf("burrow dump: %w", err)
	}
	return &Extracted{
		Dir:            dstDir,
		KernelManifest: km,
	}, nil
}

// ExtractTemp extracts diskPath into a new temporary directory owned by the
// returned Extracted value. The caller must call Close to remove it.
func ExtractTemp(ctx context.Context, run BurrowFunc, diskPath string) (*Extracted, error) {
	return ExtractTempInDir(ctx, run, diskPath, "")
}

// ExtractTempInDir extracts diskPath into a new temporary directory inside
// parent (or os.TempDir when parent is empty). The caller must call Close.
func ExtractTempInDir(ctx context.Context, run BurrowFunc, diskPath, parent string) (*Extracted, error) {
	dir, err := os.MkdirTemp(parent, "jerboa-extract-*")
	if err != nil {
		return nil, fmt.Errorf("extract image: create temp dir: %w", err)
	}
	ex, err := Extract(ctx, run, diskPath, dir)
	if err != nil {
		_ = RemoveTree(dir)
		return nil, err
	}
	ex.ownsDir = true
	return ex, nil
}

// RemoveTree removes dir and everything under it, making read-only
// directories writable first so trees dumped with restrictive modes (such as
// 0555) are cleaned up reliably. Symbolic links are never followed.
func RemoveTree(dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	_ = makeTreeWritable(dir)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove tree %s: %w", dir, err)
	}
	return nil
}

func makeTreeWritable(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil
	}
	// Ensure owner can list, traverse and unlink entries inside dir.
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(dir, info.Mode().Perm()|0o700)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("readdir %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if entry.IsDir() {
			_ = makeTreeWritable(filepath.Join(dir, entry.Name()))
		}
	}
	return nil
}

// TreeEntryKind classifies an entry inside an extracted image tree.
type TreeEntryKind string

const (
	TreeFile     TreeEntryKind = "file"
	TreeDir      TreeEntryKind = "dir"
	TreeSymlink  TreeEntryKind = "symlink"
	TreeHardlink TreeEntryKind = "hardlink"
)

// TreeEntry is a deterministic description of one entry in an extracted
// image filesystem tree, suitable for hashing (ContentUUID) and round-trip
// verification.
type TreeEntry struct {
	Path       string
	Kind       TreeEntryKind
	Mode       uint16
	UID        uint32
	GID        uint32
	LinkTarget string
	SHA256     string
	Size       int64
}

// SnapshotTree walks root without following symbolic links and returns a
// sorted list of every directory, regular file, symbolic link and hard link
// inside it. Hard links are recorded relative to the lexicographically first
// guest path sharing the same underlying inode.
func SnapshotTree(root string) ([]TreeEntry, error) {
	if root == "" {
		return nil, fmt.Errorf("snapshot tree: root is required")
	}
	var entries []TreeEntry
	hardlinks := map[hardlinkID]string{}
	var walk func(hostDir, guestPrefix string) error
	walk = func(hostDir, guestPrefix string) error {
		dirEntries, err := os.ReadDir(hostDir)
		if err != nil {
			return fmt.Errorf("snapshot tree %s: %w", hostDir, err)
		}
		sort.Slice(dirEntries, func(i, j int) bool {
			return dirEntries[i].Name() < dirEntries[j].Name()
		})
		for _, de := range dirEntries {
			name := de.Name()
			hostPath := filepath.Join(hostDir, name)
			guestPath := name
			if guestPrefix != "" {
				guestPath = guestPrefix + "/" + name
			}
			info, err := os.Lstat(hostPath)
			if err != nil {
				return fmt.Errorf("snapshot tree %s: %w", guestPath, err)
			}
			mode := info.Mode()
			switch {
			case mode&os.ModeSymlink != 0:
				target, err := os.Readlink(hostPath)
				if err != nil {
					return fmt.Errorf("snapshot tree readlink %s: %w", guestPath, err)
				}
				entries = append(entries, TreeEntry{
					Path:       guestPath,
					Kind:       TreeSymlink,
					Mode:       0o777,
					LinkTarget: target,
				})
			case mode.IsDir():
				entries = append(entries, TreeEntry{
					Path: guestPath,
					Kind: TreeDir,
					Mode: posixMode(info),
				})
				if err := walk(hostPath, guestPath); err != nil {
					return err
				}
			case mode.IsRegular():
				if id, ok := fileHardlinkID(info); ok {
					if first, seen := hardlinks[id]; seen {
						entries = append(entries, TreeEntry{
							Path:       guestPath,
							Kind:       TreeHardlink,
							Mode:       posixMode(info),
							LinkTarget: first,
						})
						continue
					}
					hardlinks[id] = guestPath
				}
				sum, size, err := hashFile(hostPath)
				if err != nil {
					return fmt.Errorf("snapshot tree hash %s: %w", guestPath, err)
				}
				entries = append(entries, TreeEntry{
					Path:   guestPath,
					Kind:   TreeFile,
					Mode:   posixMode(info),
					SHA256: sum,
					Size:   size,
				})
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	return entries, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path) //nolint:gosec // controlled extracted image tree
	if err != nil {
		return "", 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ResolveInRoot resolves guestPath inside root the way the guest kernel and
// burrow::follow do: symlinks (relative or absolute) are followed strictly
// within root, ".." is clamped at the guest root, and host paths outside root
// can never be reached. It returns the host path and the cleaned absolute
// guest path (e.g. "/usr/bin/python3.12").
func ResolveInRoot(root, guestPath string) (string, string, error) {
	return resolveInRoot(root, guestPath, true)
}

// resolveParentInRoot resolves the parent directory of guestPath strictly
// inside root (following symlinks in parent components, creating missing
// intermediate directories with mode 0755 when createMissing is true) and
// returns the host path of the parent directory and the final component name.
// The final component itself is never followed.
func resolveParentInRoot(root, guestPath string, createMissing bool) (string, string, error) {
	clean := path.Clean("/" + filepath.ToSlash(guestPath))
	if clean == "/" {
		return "", "", fmt.Errorf("path %q names the root directory", guestPath)
	}
	dirPart := path.Dir(clean)
	base := path.Base(clean)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "", "", fmt.Errorf("invalid guest path %q", guestPath)
	}
	if dirPart == "/" {
		return root, base, nil
	}
	if createMissing {
		hostParent, err := ensureDirInRoot(root, dirPart)
		if err != nil {
			return "", "", err
		}
		return hostParent, base, nil
	}
	hostParent, _, err := resolveInRoot(root, dirPart, true)
	if err != nil {
		return "", "", err
	}
	return hostParent, base, nil
}

// ensureDirInRoot walks guestDir component by component inside root,
// following any existing symlinks strictly within root and creating missing
// directories with mode 0755.
func ensureDirInRoot(root, guestDir string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("abs root %s: %w", root, err)
	}
	remaining := splitGuestPath(guestDir)
	var trail []string
	hops := 0
	for len(remaining) > 0 {
		comp := remaining[0]
		remaining = remaining[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(trail) > 0 {
				trail = trail[:len(trail)-1]
			}
			continue
		}
		nextTrail := append(append([]string(nil), trail...), comp)
		hostPath, err := joinInRoot(absRoot, nextTrail)
		if err != nil {
			return "", err
		}
		info, err := os.Lstat(hostPath)
		if os.IsNotExist(err) {
			if mkErr := os.Mkdir(hostPath, 0o755); mkErr != nil {
				return "", fmt.Errorf("mkdir /%s: %w", strings.Join(nextTrail, "/"), mkErr)
			}
			trail = nextTrail
			continue
		}
		if err != nil {
			return "", fmt.Errorf("stat /%s: %w", strings.Join(nextTrail, "/"), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", fmt.Errorf("%s: too many symbolic links", guestDir)
			}
			target, err := os.Readlink(hostPath)
			if err != nil {
				return "", fmt.Errorf("readlink /%s: %w", strings.Join(nextTrail, "/"), err)
			}
			if strings.HasPrefix(target, "/") {
				trail = nil
			}
			targetParts := splitGuestPath(target)
			remaining = append(targetParts, remaining...)
			continue
		}
		if !info.IsDir() {
			return "", fmt.Errorf("/%s is not a directory", strings.Join(nextTrail, "/"))
		}
		trail = nextTrail
	}
	return joinInRoot(absRoot, trail)
}

func resolveInRoot(root, guestPath string, followLast bool) (string, string, error) {
	if root == "" {
		return "", "", fmt.Errorf("resolve %q: root is required", guestPath)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", fmt.Errorf("abs root %s: %w", root, err)
	}
	remaining := splitGuestPath(guestPath)
	var trail []string
	hops := 0
	for len(remaining) > 0 {
		comp := remaining[0]
		remaining = remaining[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(trail) > 0 {
				trail = trail[:len(trail)-1]
			}
			continue
		}
		nextTrail := append(append([]string(nil), trail...), comp)
		hostPath, err := joinInRoot(absRoot, nextTrail)
		if err != nil {
			return "", "", err
		}
		info, err := os.Lstat(hostPath)
		if err != nil {
			return "", "", fmt.Errorf("/%s: %w", strings.Join(nextTrail, "/"), err)
		}
		isLast := len(remaining) == 0
		if info.Mode()&os.ModeSymlink != 0 && (!isLast || followLast) {
			hops++
			if hops > maxSymlinkHops {
				return "", "", fmt.Errorf("%s: too many symbolic links", guestPath)
			}
			target, err := os.Readlink(hostPath)
			if err != nil {
				return "", "", fmt.Errorf("readlink /%s: %w", strings.Join(nextTrail, "/"), err)
			}
			if strings.HasPrefix(target, "/") {
				trail = nil
			}
			targetParts := splitGuestPath(target)
			remaining = append(targetParts, remaining...)
			continue
		}
		if !isLast && !info.IsDir() {
			return "", "", fmt.Errorf("/%s is not a directory", strings.Join(nextTrail, "/"))
		}
		trail = nextTrail
	}
	resolvedGuest := "/" + strings.Join(trail, "/")
	finalHost, err := joinInRoot(absRoot, trail)
	if err != nil {
		return "", "", err
	}
	return finalHost, resolvedGuest, nil
}

func splitGuestPath(p string) []string {
	var parts []string
	for _, s := range strings.Split(filepath.ToSlash(p), "/") {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return parts
}

// joinInRoot joins trail components onto absRoot and verifies the result stays
// strictly within absRoot.
func joinInRoot(absRoot string, trail []string) (string, error) {
	if len(trail) == 0 {
		return absRoot, nil
	}
	elems := make([]string, 0, len(trail)+1)
	elems = append(elems, absRoot)
	for _, c := range trail {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, "/\\\x00") {
			return "", fmt.Errorf("invalid guest path component %q", c)
		}
		elems = append(elems, c)
	}
	joined := filepath.Clean(filepath.Join(elems...))
	if joined == absRoot {
		return absRoot, nil
	}
	if !strings.HasPrefix(joined, absRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("guest path %q escapes root", strings.Join(trail, "/"))
	}
	return joined, nil
}

func burrowMessages(stderr string) string {
	var told []string
	for _, line := range strings.Split(stderr, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "burrow: "); ok {
			told = append(told, rest)
		}
	}
	return strings.Join(told, "; ")
}

type limitedCollector struct {
	buf      []byte
	max      int
	overflow bool
}

func (l *limitedCollector) Write(p []byte) (int, error) {
	if l.overflow {
		return len(p), nil
	}
	if len(l.buf)+len(p) > l.max {
		l.overflow = true
		return len(p), nil
	}
	l.buf = append(l.buf, p...)
	return len(p), nil
}

func (l *limitedCollector) bytes() []byte { return l.buf }
