package image

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/imageconfig"
)

// Exported holds a POSIX tar archive of a Burrow image's filesystem along with
// its in-disk kernel manifest. Unlike host directory dumps, tar archives
// preserve contents, exact POSIX modes, per-file UID/GID owners, symbolic
// links, hard links and case-sensitive names identically on Linux, macOS and
// Windows.
type Exported struct {
	TarPath        string
	KernelManifest KernelManifest
	ownsFile       bool
}

// Close removes TarPath if it was created by ExportTemp. Safe to call multiple
// times or on a nil receiver.
func (e *Exported) Close() error {
	if e == nil || !e.ownsFile || e.TarPath == "" {
		return nil
	}
	p := e.TarPath
	e.TarPath = ""
	e.ownsFile = false
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove exported tar %s: %w", p, err)
	}
	return nil
}

// BurrowSupportsTar reports whether the burrow binary run by fn supports the
// `export` subcommand and `mkfs --from-tar` flag. Used so builds can prefer
// cross-platform tar layering when available and fall back to Unix directory
// extraction on older burrow binaries.
func BurrowSupportsTar(ctx context.Context, run BurrowFunc) bool {
	if run == nil {
		return false
	}
	cmd := run(ctx, "--help")
	out := &boundedBuffer{max: burrowSaidMax}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return false
	}
	s := out.String()
	return strings.Contains(s, "export") && strings.Contains(s, "--from-tar")
}

// ExportTar reads the kernel manifest of diskPath and exports its filesystem
// tree as a POSIX PAX/USTAR tar archive at tarPath using `burrow export`.
// Works identically on Linux, macOS and Windows.
func ExportTar(ctx context.Context, run BurrowFunc, diskPath, tarPath string) (*Exported, error) {
	if run == nil {
		return nil, fmt.Errorf("export image: burrow tool is required")
	}
	if diskPath == "" {
		return nil, fmt.Errorf("export image: disk path is required")
	}
	if tarPath == "" {
		return nil, fmt.Errorf("export image: destination tar path is required")
	}
	km, err := ReadKernelManifest(ctx, run, diskPath)
	if err != nil {
		return nil, fmt.Errorf("export image: %w", err)
	}
	cmd := run(ctx, "export", diskPath, tarPath)
	said := &boundedBuffer{max: burrowSaidMax}
	cmd.Stdout = io.Discard
	cmd.Stderr = said
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tarPath)
		if msg := burrowMessages(said.String()); msg != "" {
			return nil, fmt.Errorf("burrow export: %s: %w", msg, err)
		}
		return nil, fmt.Errorf("burrow export: %w", err)
	}
	return &Exported{
		TarPath:        tarPath,
		KernelManifest: km,
	}, nil
}

// ExportTemp exports diskPath to a temporary POSIX tar file owned by the
// returned Exported value. The caller must call Close to remove it.
func ExportTemp(ctx context.Context, run BurrowFunc, diskPath string) (*Exported, error) {
	return ExportTempInDir(ctx, run, diskPath, "")
}

// ExportTempInDir exports diskPath to a temporary POSIX tar file inside dir
// (or os.TempDir when dir is empty). The caller must call Close to remove it.
func ExportTempInDir(ctx context.Context, run BurrowFunc, diskPath, dir string) (*Exported, error) {
	f, err := os.CreateTemp(dir, "jerboa-export-*.tar")
	if err != nil {
		return nil, fmt.Errorf("export image: create temp tar: %w", err)
	}
	tarPath := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(tarPath)
		return nil, fmt.Errorf("export image: close temp tar: %w", err)
	}
	ex, err := ExportTar(ctx, run, diskPath, tarPath)
	if err != nil {
		_ = os.Remove(tarPath)
		return nil, err
	}
	ex.ownsFile = true
	return ex, nil
}

// SnapshotTar reads a POSIX tar archive at tarPath and returns a deterministic,
// sorted slice of TreeEntry records describing every file, directory, symbolic
// link and hard link, including exact POSIX modes and per-file UID/GID owners.
func SnapshotTar(tarPath string) ([]TreeEntry, error) {
	if tarPath == "" {
		return nil, fmt.Errorf("snapshot tar: path is required")
	}
	f, err := os.Open(tarPath) //nolint:gosec // controlled exported image tar
	if err != nil {
		return nil, fmt.Errorf("snapshot tar: %w", err)
	}
	defer func() { _ = f.Close() }()
	tr := tar.NewReader(f)
	var entries []TreeEntry
	count := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot tar: %w", err)
		}
		count++
		if count > maxTarEntries {
			return nil, fmt.Errorf("snapshot tar: archive exceeds %d entries", maxTarEntries)
		}
		rel, ok, err := cleanTarRel(hdr.Name)
		if err != nil {
			return nil, fmt.Errorf("snapshot tar: %w", err)
		}
		if !ok {
			continue
		}
		mode := uint16(hdr.Mode & 0o7777) //nolint:gosec // masked to 12 POSIX mode bits
		uid := uint32(max(hdr.Uid, 0))    //nolint:gosec // validated non-negative
		gid := uint32(max(hdr.Gid, 0))    //nolint:gosec // validated non-negative
		switch hdr.Typeflag {
		case tar.TypeDir:
			entries = append(entries, TreeEntry{
				Path: rel,
				Kind: TreeDir,
				Mode: mode,
				UID:  uid,
				GID:  gid,
			})
		case tar.TypeSymlink:
			entries = append(entries, TreeEntry{
				Path:       rel,
				Kind:       TreeSymlink,
				Mode:       mode,
				UID:        uid,
				GID:        gid,
				LinkTarget: hdr.Linkname,
			})
		case tar.TypeLink:
			target, _, err := cleanTarRel(hdr.Linkname)
			if err != nil {
				return nil, fmt.Errorf("snapshot tar %s: %w", rel, err)
			}
			entries = append(entries, TreeEntry{
				Path:       rel,
				Kind:       TreeHardlink,
				Mode:       mode,
				UID:        uid,
				GID:        gid,
				LinkTarget: target,
			})
		case tar.TypeReg, 0:
			h := sha256.New()
			n, err := io.Copy(h, tr)
			if err != nil {
				return nil, fmt.Errorf("snapshot tar %s: %w", rel, err)
			}
			entries = append(entries, TreeEntry{
				Path:   rel,
				Kind:   TreeFile,
				Mode:   mode,
				UID:    uid,
				GID:    gid,
				SHA256: hex.EncodeToString(h.Sum(nil)),
				Size:   n,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})
	return entries, nil
}

// maxTarEntries caps the number of entries IndexTar and SnapshotTar will
// accept from a single base tar archive.
const maxTarEntries = 1_000_000

// TarEntryMeta is the indexed header metadata of one entry in a base tar.
type TarEntryMeta struct {
	Path       string // clean relative guest path (no leading slash)
	Typeflag   byte
	Mode       int64
	UID        int
	GID        int
	Size       int64
	ModTime    time.Time
	Linkname   string
	Order      int   // 0-based order of appearance in the tar archive
	DataOffset int64 // byte offset of payload start in tarPath (regular files)
	HasOffset  bool  // true when DataOffset was recorded via Seek
}

// TarIndex indexes a POSIX tar archive in memory so Jerboa can resolve guest
// paths (including symlinks) and read small files (like /etc/passwd) without
// extracting anything onto the host filesystem.
type TarIndex struct {
	tarPath string
	entries map[string]TarEntryMeta
}

// IndexTar scans tarPath once and returns its TarIndex.
func IndexTar(tarPath string) (*TarIndex, error) {
	f, err := os.Open(tarPath) //nolint:gosec // controlled exported image tar
	if err != nil {
		return nil, fmt.Errorf("index tar: %w", err)
	}
	defer func() { _ = f.Close() }()
	tr := tar.NewReader(f)
	idx := &TarIndex{
		tarPath: tarPath,
		entries: map[string]TarEntryMeta{},
	}
	order := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("index tar: %w", err)
		}
		order++
		if order > maxTarEntries {
			return nil, fmt.Errorf("index tar: archive exceeds %d entries", maxTarEntries)
		}
		rel, ok, err := cleanTarRel(hdr.Name)
		if err != nil {
			return nil, fmt.Errorf("index tar: %w", err)
		}
		if !ok {
			continue
		}
		tf := hdr.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		var dataOff int64
		var hasOff bool
		if tf == tar.TypeReg {
			off, serr := f.Seek(0, io.SeekCurrent)
			if serr != nil {
				return nil, fmt.Errorf("index tar seek %s: %w", rel, serr)
			}
			dataOff = off
			hasOff = true
		}
		idx.entries[rel] = TarEntryMeta{
			Path:       rel,
			Typeflag:   tf,
			Mode:       hdr.Mode,
			UID:        hdr.Uid,
			GID:        hdr.Gid,
			Size:       hdr.Size,
			ModTime:    hdr.ModTime,
			Linkname:   hdr.Linkname,
			Order:      order,
			DataOffset: dataOff,
			HasOffset:  hasOff,
		}
	}
	return idx, nil
}

// Has reports whether guestPath exists in the tar archive (following symlinks
// in parent components, not the final component).
func (idx *TarIndex) Has(guestPath string) bool {
	if idx == nil {
		return false
	}
	_, _, err := idx.resolve(guestPath, false)
	return err == nil
}

// Resolve resolves guestPath strictly inside the tar archive, following
// symbolic links (relative and absolute) up to maxSymlinkHops.
func (idx *TarIndex) Resolve(guestPath string) (string, TarEntryMeta, error) {
	return idx.resolve(guestPath, true)
}

func (idx *TarIndex) resolve(guestPath string, followLast bool) (string, TarEntryMeta, error) {
	if idx == nil {
		return "", TarEntryMeta{}, fmt.Errorf("tar index is nil")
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
		key := strings.Join(nextTrail, "/")
		meta, ok := idx.entries[key]
		if !ok {
			return "", TarEntryMeta{}, fmt.Errorf("/%s: not in base image", key)
		}
		isLast := len(remaining) == 0
		if meta.Typeflag == tar.TypeSymlink && (!isLast || followLast) {
			hops++
			if hops > maxSymlinkHops {
				return "", TarEntryMeta{}, fmt.Errorf("%s: too many symbolic links", guestPath)
			}
			if strings.HasPrefix(meta.Linkname, "/") {
				trail = nil
			}
			remaining = append(splitGuestPath(meta.Linkname), remaining...)
			continue
		}
		if !isLast && meta.Typeflag != tar.TypeDir {
			return "", TarEntryMeta{}, fmt.Errorf("/%s is not a directory", key)
		}
		trail = nextTrail
	}
	if len(trail) == 0 {
		return "", TarEntryMeta{Typeflag: tar.TypeDir, Mode: 0o755}, nil
	}
	key := strings.Join(trail, "/")
	meta, ok := idx.entries[key]
	if !ok {
		return "", TarEntryMeta{}, fmt.Errorf("/%s: not in base image", key)
	}
	return key, meta, nil
}

// ResolveParent resolves any existing symlinks in the parent components of
// guestPath strictly inside the guest root, returning the canonical clean
// relative guest path (without leading slash). Missing parent directories are
// kept as-is so overlay files can create new subdirectories cleanly.
func (idx *TarIndex) ResolveParent(guestPath string) (string, error) {
	clean := path.Clean("/" + filepath.ToSlash(guestPath))
	if clean == "/" {
		return "", fmt.Errorf("path %q names the root directory", guestPath)
	}
	dirPart := path.Dir(clean)
	base := path.Base(clean)
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("invalid guest path %q", guestPath)
	}
	if dirPart == "/" || idx == nil {
		return strings.TrimPrefix(clean, "/"), nil
	}
	remaining := splitGuestPath(dirPart)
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
		key := strings.Join(nextTrail, "/")
		meta, ok := idx.entries[key]
		if !ok {
			trail = nextTrail
			continue
		}
		if meta.Typeflag == tar.TypeSymlink {
			hops++
			if hops > maxSymlinkHops {
				return "", fmt.Errorf("%s: too many symbolic links", guestPath)
			}
			if strings.HasPrefix(meta.Linkname, "/") {
				trail = nil
			}
			remaining = append(splitGuestPath(meta.Linkname), remaining...)
			continue
		}
		if meta.Typeflag != tar.TypeDir {
			return "", fmt.Errorf("/%s is not a directory", key)
		}
		trail = nextTrail
	}
	if len(trail) == 0 {
		return base, nil
	}
	return strings.Join(trail, "/") + "/" + base, nil
}

// ReadFile resolves guestPath (following symlinks and hard links) inside the
// tar archive and returns up to maxBytes of its content.
func (idx *TarIndex) ReadFile(guestPath string, maxBytes int64) ([]byte, error) {
	resolved, meta, err := idx.Resolve(guestPath)
	if err != nil {
		return nil, err
	}
	for hops := 0; meta.Typeflag == tar.TypeLink; hops++ {
		if hops >= maxSymlinkHops {
			return nil, fmt.Errorf("/%s: too many hard link hops", guestPath)
		}
		target, ok, err := cleanTarRel(meta.Linkname)
		if err != nil || !ok {
			return nil, fmt.Errorf("/%s: invalid hard link target %q", resolved, meta.Linkname)
		}
		resolved = target
		meta, ok = idx.entries[resolved]
		if !ok {
			return nil, fmt.Errorf("/%s: hard link target /%s missing", guestPath, resolved)
		}
	}
	if meta.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("/%s is not a regular file", resolved)
	}
	if meta.Size > maxBytes {
		return nil, fmt.Errorf("/%s exceeds %d bytes", resolved, maxBytes)
	}
	if meta.Size == 0 {
		return []byte{}, nil
	}
	if !meta.HasOffset {
		return nil, fmt.Errorf("/%s: missing data offset in tar index", resolved)
	}
	f, err := os.Open(idx.tarPath) //nolint:gosec // controlled exported image tar
	if err != nil {
		return nil, fmt.Errorf("open base tar: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(meta.DataOffset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek /%s in base tar: %w", resolved, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, meta.Size))
	if err != nil {
		return nil, fmt.Errorf("read /%s from base tar: %w", resolved, err)
	}
	if int64(len(data)) != meta.Size {
		return nil, fmt.Errorf("short read /%s from base tar: got %d, want %d", resolved, len(data), meta.Size)
	}
	return data, nil
}

// DefaultHome mirrors defaultHome for a base tar: the single directory under
// /home if there is exactly one, else homeDir (/root).
func (idx *TarIndex) DefaultHome() string {
	if idx == nil {
		return homeDir
	}
	var only string
	for rel, meta := range idx.entries {
		rest, ok := strings.CutPrefix(rel, "home/")
		if !ok {
			continue
		}
		name, below, nested := strings.Cut(rest, "/")
		if name == "" || (!nested && meta.Typeflag != tar.TypeDir) || (nested && below == "") {
			continue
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

// passwdHomeBytes parses uid's home directory from /etc/passwd bytes.
func passwdHomeBytes(data []byte, uid uint64) string {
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

// cleanTarRel validates and normalises a POSIX tar entry name to a clean
// relative guest path (no leading slash). Paths containing "..", NUL bytes or
// backslashes are explicitly rejected. Returns ("", false, nil) for root ("." / "/").
func cleanTarRel(name string) (string, bool, error) {
	if strings.ContainsRune(name, 0) {
		return "", false, fmt.Errorf("tar path %q contains NUL byte", name)
	}
	if strings.ContainsRune(name, '\\') {
		return "", false, fmt.Errorf("tar path %q contains backslash", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", false, fmt.Errorf("tar path %q must not contain '..'", name)
		}
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+name), "/")
	if cleaned == "" || cleaned == "." {
		return "", false, nil
	}
	return cleaned, true, nil
}

// burrowTarArgs builds the `burrow mkfs --from-tar` command line. It omits
// --owner so per-file owners stored in the tar archive are preserved.
func burrowTarArgs(cfg BuildConfig, img, fromTar string, size int64) []string {
	args := []string{
		"mkfs", img,
		"--from-tar", fromTar,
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

type tarOverlayItem struct {
	guestPath string
	hostPath  string
	isDir     bool
	mode      os.FileMode // 0 means preserve source mode
	data      []byte      // non-nil for synthetic files (templates, spec)
	symlink   string      // non-empty for synthetic symlinks (templates)
}

// buildBurrowFromTar merges cfg.BaseTar with cfg.PkgFiles, optional
// cfg.BinaryPath, cfg.Process.Cwd and cfg.Templates into a single POSIX tar
// archive, then runs `burrow mkfs --from-tar` without extracting guest files
// to the host filesystem.
func buildBurrowFromTar(ctx context.Context, cfg BuildConfig, img string, minDisk int64) error {
	baseIdx, err := IndexTar(cfg.BaseTar)
	if err != nil {
		return err
	}

	// Resolve all overlay items against the base tar's symlink map.
	overlays := make([]tarOverlayItem, 0, len(cfg.PkgFiles)+2)
	overlayByPath := map[string]int{}
	addOverlay := func(item tarOverlayItem) {
		if prev, exists := overlayByPath[item.guestPath]; exists {
			overlays[prev] = item
			return
		}
		overlayByPath[item.guestPath] = len(overlays)
		overlays = append(overlays, item)
	}

	for _, f := range cfg.PkgFiles {
		guest := f.GuestPath
		if guest == "" {
			guest = filepath.Base(f.HostPath)
		}
		resolved, err := baseIdx.ResolveParent(guest)
		if err != nil {
			return fmt.Errorf("stage %s: %w", guest, err)
		}
		addOverlay(tarOverlayItem{
			guestPath: resolved,
			hostPath:  f.HostPath,
			isDir:     f.IsDir,
			mode:      f.Mode.Perm(),
		})
	}
	if cfg.BinaryPath != "" {
		prog := programGuestPath(cfg)
		resolved, err := baseIdx.ResolveParent(prog)
		if err != nil {
			return fmt.Errorf("stage %s: %w", prog, err)
		}
		addOverlay(tarOverlayItem{
			guestPath: resolved,
			hostPath:  cfg.BinaryPath,
			mode:      0o755,
		})
	}
	if cfg.Process.Cwd != "" && cfg.Process.Cwd != "/" {
		cwd := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(cfg.Process.Cwd)), "/")
		if _, _, err := baseIdx.Resolve("/" + cwd); err != nil {
			resolved, rerr := baseIdx.ResolveParent(cwd)
			if rerr != nil {
				return fmt.Errorf("stage %s: %w", cfg.Process.Cwd, rerr)
			}
			if _, exists := overlayByPath[resolved]; !exists {
				addOverlay(tarOverlayItem{guestPath: resolved, isDir: true})
			}
		}
	}

	// Stage templates directly into the overlay set (no host symlinks needed).
	if cfg.Templates != nil {
		tmplItems, warnings, err := stageTemplatesForTar(baseIdx, overlays, overlayByPath, cfg.Templates)
		if err != nil {
			return err
		}
		if cfg.Warn != nil {
			for _, w := range warnings {
				cfg.Warn(w)
			}
		}
		for _, item := range tmplItems {
			addOverlay(item)
		}
	}

	// Identify which base entries are replaced by an overlay (non-directory
	// overlays replace any base entry at that exact path; directory overlays
	// keep an existing base directory's mode/uid/gid).
	replaced := map[string]bool{}
	for _, item := range overlays {
		if item.isDir {
			if meta, ok := baseIdx.entries[item.guestPath]; ok && meta.Typeflag == tar.TypeDir {
				continue
			}
		}
		replaced[item.guestPath] = true
	}

	// If a base regular file is replaced AND another base entry is a hard link
	// pointing to it, promote the survivor that appears FIRST in tar order to a
	// regular file holding the original bytes (matching POSIX unlink+create
	// semantics and ensuring later hard links always name an earlier tar entry).
	promotedTarget := map[string]string{}  // oldRegTarget -> first surviving hardlink path (in tar order)
	repointHardlink := map[string]string{} // other hardlink path -> promoted path
	needOriginalBytes := map[string]bool{}
	byTarget := map[string][]TarEntryMeta{}
	for _, meta := range baseIdx.entries {
		if meta.Typeflag != tar.TypeLink || replaced[meta.Path] {
			continue
		}
		// Resolve chained links to the underlying regular file in baseIdx.
		origTarget, ok, err := cleanTarRel(meta.Linkname)
		if err != nil || !ok {
			continue
		}
		for hops := 0; hops < maxSymlinkHops; hops++ {
			tm, exists := baseIdx.entries[origTarget]
			if !exists || tm.Typeflag != tar.TypeLink {
				break
			}
			next, nok, nerr := cleanTarRel(tm.Linkname)
			if nerr != nil || !nok {
				break
			}
			origTarget = next
		}
		tm, exists := baseIdx.entries[origTarget]
		if !exists || tm.Typeflag != tar.TypeReg || !replaced[origTarget] {
			continue
		}
		byTarget[origTarget] = append(byTarget[origTarget], meta)
	}
	for origTarget, survivors := range byTarget {
		sort.Slice(survivors, func(i, j int) bool {
			return survivors[i].Order < survivors[j].Order
		})
		promotedTarget[origTarget] = survivors[0].Path
		needOriginalBytes[origTarget] = true
		for _, other := range survivors[1:] {
			repointHardlink[other.Path] = survivors[0].Path
		}
	}
	promotedFrom := map[string]string{} // promotedPath -> origTarget
	for origTarget, promotedPath := range promotedTarget {
		promotedFrom[promotedPath] = origTarget
	}

	mergedFile, err := os.CreateTemp("", "jerboa-merged-*.tar")
	if err != nil {
		return fmt.Errorf("stage merged tar: %w", err)
	}
	mergedPath := mergedFile.Name()
	defer func() { _ = os.Remove(mergedPath) }()

	held, err := writeMergedTar(mergedFile, cfg, baseIdx, overlays, replaced, needOriginalBytes, promotedFrom, repointHardlink)
	if cerr := mergedFile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}

	size := held + held/4 + burrowSlack
	if minDisk > size {
		size = minDisk
	}
	size = (size + 1<<20 - 1) &^ (1<<20 - 1)

	return runBurrowBuild(ctx, cfg, burrowTarArgs(cfg, img, mergedPath, size))
}

func writeMergedTar(
	dst io.Writer,
	cfg BuildConfig,
	baseIdx *TarIndex,
	overlays []tarOverlayItem,
	replaced map[string]bool,
	needOriginalBytes map[string]bool,
	promotedFrom map[string]string,
	repointHardlink map[string]string,
) (int64, error) {
	tw := tar.NewWriter(dst)
	var held int64
	stamp := fileTime(cfg.Created)

	// 1. Stream surviving base entries verbatim (preserving mode, uid, gid,
	// symlinks, hard links, case-sensitive names and PAX fields). Any replaced
	// regular file that still has a surviving hard link is spooled to a temp
	// file rather than buffered in memory so multi-GB files cannot OOM the build.
	type spooledFile struct {
		path string
		size int64
		meta TarEntryMeta
	}
	savedOriginal := map[string]spooledFile{}
	defer func() {
		for _, s := range savedOriginal {
			_ = os.Remove(s.path)
		}
	}()
	srcFile, err := os.Open(cfg.BaseTar) //nolint:gosec // controlled exported image tar
	if err != nil {
		return 0, fmt.Errorf("open base tar: %w", err)
	}
	defer func() { _ = srcFile.Close() }()
	tr := tar.NewReader(srcFile)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("read base tar: %w", err)
		}
		rel, ok, err := cleanTarRel(hdr.Name)
		if err != nil {
			return 0, fmt.Errorf("read base tar: %w", err)
		}
		if !ok {
			// Preserve root metadata entry ("./") if present.
			if hdr.Typeflag == tar.TypeDir {
				outHdr := *hdr
				outHdr.Format = tar.FormatPAX
				outHdr.PAXRecords = nil
				if err := tw.WriteHeader(&outHdr); err != nil {
					return 0, fmt.Errorf("write merged root header: %w", err)
				}
			}
			continue
		}
		if replaced[rel] {
			if needOriginalBytes[rel] {
				tmp, err := os.CreateTemp("", "jerboa-hardlink-*")
				if err != nil {
					return 0, fmt.Errorf("spool replaced base file %s: %w", rel, err)
				}
				n, copyErr := io.Copy(tmp, tr)
				closeErr := tmp.Close()
				if copyErr != nil || closeErr != nil {
					_ = os.Remove(tmp.Name())
					if copyErr != nil {
						return 0, fmt.Errorf("spool replaced base file %s: %w", rel, copyErr)
					}
					return 0, fmt.Errorf("spool replaced base file %s: %w", rel, closeErr)
				}
				savedOriginal[rel] = spooledFile{
					path: tmp.Name(),
					size: n,
					meta: TarEntryMeta{
						Mode:    hdr.Mode,
						UID:     hdr.Uid,
						GID:     hdr.Gid,
						ModTime: hdr.ModTime,
					},
				}
			}
			continue
		}
		outHdr := *hdr
		outHdr.Format = tar.FormatPAX
		outHdr.PAXRecords = nil
		if hdr.Typeflag == tar.TypeLink {
			if origTarget, promoted := promotedFrom[rel]; promoted {
				spooled, ok := savedOriginal[origTarget]
				if !ok {
					return 0, fmt.Errorf("hardlink %s target %s not seen before link", rel, origTarget)
				}
				outHdr.Typeflag = tar.TypeReg
				outHdr.Linkname = ""
				outHdr.Size = spooled.size
				outHdr.Mode = spooled.meta.Mode
				outHdr.Uid = spooled.meta.UID
				outHdr.Gid = spooled.meta.GID
				if err := tw.WriteHeader(&outHdr); err != nil {
					return 0, fmt.Errorf("write promoted hardlink %s: %w", rel, err)
				}
				sf, err := os.Open(spooled.path) //nolint:gosec // temp file created above
				if err != nil {
					return 0, fmt.Errorf("open spooled hardlink %s: %w", rel, err)
				}
				n, copyErr := io.Copy(tw, sf)
				_ = sf.Close()
				if copyErr != nil {
					return 0, fmt.Errorf("write promoted hardlink data %s: %w", rel, copyErr)
				}
				held += n
				continue
			}
			if newTarget, repointed := repointHardlink[rel]; repointed {
				outHdr.Linkname = newTarget
			}
		}
		if err := tw.WriteHeader(&outHdr); err != nil {
			return 0, fmt.Errorf("write base entry %s: %w", rel, err)
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0 {
			n, err := io.Copy(tw, tr)
			if err != nil {
				return 0, fmt.Errorf("copy base entry %s: %w", rel, err)
			}
			held += n
		}
	}

	// 2. Write overlay entries in deterministic sorted order.
	sortedOverlays := append([]tarOverlayItem(nil), overlays...)
	sort.Slice(sortedOverlays, func(i, j int) bool {
		return sortedOverlays[i].guestPath < sortedOverlays[j].guestPath
	})
	for _, item := range sortedOverlays {
		if item.isDir {
			if meta, ok := baseIdx.entries[item.guestPath]; ok && meta.Typeflag == tar.TypeDir {
				continue // base directory kept with its original mode/uid/gid
			}
			hdr := &tar.Header{
				Name:     item.guestPath + "/",
				Typeflag: tar.TypeDir,
				Mode:     0o755,
				ModTime:  stamp,
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return 0, fmt.Errorf("write overlay dir %s: %w", item.guestPath, err)
			}
			continue
		}
		if item.symlink != "" {
			hdr := &tar.Header{
				Name:     item.guestPath,
				Typeflag: tar.TypeSymlink,
				Linkname: item.symlink,
				Mode:     0o777,
				ModTime:  stamp,
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return 0, fmt.Errorf("write overlay symlink %s: %w", item.guestPath, err)
			}
			continue
		}
		if item.data != nil {
			mode := item.mode
			if mode == 0 {
				mode = 0o644
			}
			hdr := &tar.Header{
				Name:     item.guestPath,
				Typeflag: tar.TypeReg,
				Mode:     int64(mode & 0o7777),
				Size:     int64(len(item.data)),
				ModTime:  stamp,
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return 0, fmt.Errorf("write overlay file %s: %w", item.guestPath, err)
			}
			if _, err := tw.Write(item.data); err != nil {
				return 0, fmt.Errorf("write overlay file data %s: %w", item.guestPath, err)
			}
			held += int64(len(item.data))
			continue
		}
		f, err := os.Open(item.hostPath) //nolint:gosec // build context/package file
		if err != nil {
			return 0, fmt.Errorf("stage %s: open %s: %w", item.guestPath, item.hostPath, err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return 0, fmt.Errorf("stage %s: stat %s: %w", item.guestPath, item.hostPath, err)
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return 0, fmt.Errorf("stage %s: %s is not a regular file", item.guestPath, item.hostPath)
		}
		mode := item.mode
		if mode == 0 {
			mode = info.Mode().Perm()
		}
		hdr := &tar.Header{
			Name:     item.guestPath,
			Typeflag: tar.TypeReg,
			Mode:     int64(mode & 0o7777),
			Size:     info.Size(),
			ModTime:  stamp,
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return 0, fmt.Errorf("stage %s: write tar header: %w", item.guestPath, err)
		}
		n, err := io.Copy(tw, f)
		_ = f.Close()
		if err != nil {
			return 0, fmt.Errorf("stage %s: copy to tar: %w", item.guestPath, err)
		}
		held += n
	}

	if err := tw.Close(); err != nil {
		return 0, fmt.Errorf("close merged tar: %w", err)
	}
	return held, nil
}

// stageTemplatesForTar mirrors imageconfig.Stage for tar-based builds without
// touching the host filesystem or creating host symlinks.
func stageTemplatesForTar(
	baseIdx *TarIndex,
	overlays []tarOverlayItem,
	overlayByPath map[string]int,
	s *imageconfig.Spec,
) ([]tarOverlayItem, []string, error) {
	if err := s.Validate(); err != nil {
		return nil, nil, err
	}
	jerboaDir := strings.TrimPrefix(imageconfig.Dir, "/")
	if baseIdx.Has(jerboaDir) {
		return nil, nil, fmt.Errorf("templates: the image has %s already, which Jerboa keeps for itself", imageconfig.Dir)
	}
	for p := range overlayByPath {
		if p == jerboaDir || strings.HasPrefix(p, jerboaDir+"/") {
			return nil, nil, fmt.Errorf("templates: the image has %s already, which Jerboa keeps for itself", imageconfig.Dir)
		}
	}

	defaults, rendered := s.Defaults()
	used := map[string]bool{}
	var added []tarOverlayItem

	readCandidate := func(guest string) ([]byte, os.FileMode, error) {
		rel := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(guest)), "/")
		if idx, ok := overlayByPath[rel]; ok {
			it := overlays[idx]
			if it.isDir || it.symlink != "" {
				return nil, 0, fmt.Errorf("templates: %s is not a regular file", guest)
			}
			info, err := os.Lstat(it.hostPath)
			if err != nil {
				return nil, 0, fmt.Errorf("templates: %s is not in the image: %w", guest, err)
			}
			if !info.Mode().IsRegular() {
				return nil, 0, fmt.Errorf("templates: %s is not a regular file", guest)
			}
			if info.Size() > imageconfig.MaxTemplateSize {
				return nil, 0, fmt.Errorf("templates: %s is larger than %d bytes", guest, imageconfig.MaxTemplateSize)
			}
			data, err := os.ReadFile(it.hostPath) //nolint:gosec // build context file
			if err != nil {
				return nil, 0, fmt.Errorf("templates: read %s: %w", guest, err)
			}
			mode := it.mode
			if mode == 0 {
				mode = info.Mode().Perm()
			}
			return data, mode, nil
		}
		meta, ok := baseIdx.entries[rel]
		if !ok {
			return nil, 0, fmt.Errorf("templates: %s is not in the image", guest)
		}
		if meta.Typeflag != tar.TypeReg {
			return nil, 0, fmt.Errorf("templates: %s is not a regular file", guest)
		}
		if meta.Size > imageconfig.MaxTemplateSize {
			return nil, 0, fmt.Errorf("templates: %s is larger than %d bytes", guest, imageconfig.MaxTemplateSize)
		}
		data, err := baseIdx.ReadFile("/"+rel, imageconfig.MaxTemplateSize)
		if err != nil {
			return nil, 0, fmt.Errorf("templates: read %s: %w", guest, err)
		}
		return data, os.FileMode(meta.Mode & 0o777), nil //nolint:gosec // masked to 9 perm bits
	}

	for _, f := range s.Files {
		data, mode, err := readCandidate(f)
		if err != nil {
			return nil, nil, err
		}
		for _, n := range imageconfig.Refs(data) {
			used[n] = true
		}
		added = append(added, tarOverlayItem{
			guestPath: strings.TrimPrefix(imageconfig.TemplatesDir+f, "/"),
			data:      data,
			mode:      mode,
		})
		if rendered {
			out, err := imageconfig.Render(data, defaults)
			if err != nil {
				return nil, nil, fmt.Errorf("templates: %s: %w", f, err)
			}
			added = append(added, tarOverlayItem{
				guestPath: strings.TrimPrefix(imageconfig.ConfigDir+f, "/"),
				data:      out,
				mode:      mode,
			})
		}
		added = append(added, tarOverlayItem{
			guestPath: strings.TrimPrefix(f, "/"),
			symlink:   imageconfig.ConfigDir + f,
		})
	}
	if s.Init != nil && s.Init.Engine == imageconfig.EngineMySQL {
		added = append(added, tarOverlayItem{
			guestPath: strings.TrimPrefix(imageconfig.ConfigDir+imageconfig.InitSQLFile, "/"),
			data:      []byte{},
			mode:      0o644,
		})
	}
	for _, n := range imageconfig.EngineVars(s.Init) {
		used[n] = true
	}
	spec, err := s.Marshal()
	if err != nil {
		return nil, nil, err
	}
	added = append(added, tarOverlayItem{
		guestPath: strings.TrimPrefix(imageconfig.SpecPath, "/"),
		data:      spec,
		mode:      0o644,
	})
	var warnings []string
	for _, n := range s.Names() {
		if !used[n] {
			warnings = append(warnings, fmt.Sprintf("templates: no template uses ${%s}", n))
		}
	}
	return added, warnings, nil
}

// ErrSubtreeNotFound and ErrSubtreeNotDir distinguish invalid --src arguments
// from host I/O or archive errors during SubtreeTar.
var (
	ErrSubtreeNotFound = errors.New("subtree not found")
	ErrSubtreeNotDir   = errors.New("subtree is not a directory")
)

// SubtreeTar copies all entries under srcSubtree (e.g. "/var/lib/postgresql/data",
// or "/" for the full image) from srcTar into a new POSIX tar at dstTar,
// rebasing their paths so srcSubtree's children sit at the archive root.
// When srcSubtree is a directory in srcTar, its own header is emitted as "./"
// so the destination root keeps its exact POSIX mode and UID/GID owner.
// Exact POSIX modes, per-file UID/GID owners, symlinks and hard links are
// preserved. Returns the number of entries written; removes dstTar and returns
// an error if any step fails or no entries matched srcSubtree.
func SubtreeTar(srcTar, srcSubtree, dstTar string) (int64, error) {
	if srcTar == "" || dstTar == "" {
		return 0, fmt.Errorf("subtree tar: source and destination tar paths are required")
	}
	want, _, err := cleanTarRel(srcSubtree)
	if err != nil {
		return 0, fmt.Errorf("%w: subtree tar --src: %w", ErrSubtreeNotFound, err)
	}
	idx, err := IndexTar(srcTar)
	if err != nil {
		return 0, fmt.Errorf("subtree tar: %w", err)
	}
	// Resolve any symlinks in srcSubtree itself (e.g. /var/run -> /run).
	if want != "" {
		if resolved, meta, rerr := idx.Resolve("/" + want); rerr == nil {
			if meta.Typeflag != tar.TypeDir {
				return 0, fmt.Errorf("%w: subtree tar: /%s is not a directory", ErrSubtreeNotDir, want)
			}
			want = resolved
		}
	}

	rebase := func(rel string) (string, bool) {
		switch {
		case want == "":
			return rel, rel != ""
		case rel == want:
			return "", false
		case strings.HasPrefix(rel, want+"/"):
			return strings.TrimPrefix(rel, want+"/"), true
		default:
			return "", false
		}
	}

	// If a hard link inside the subtree points to a target outside the subtree,
	// spool that outside target and promote the survivor that appears FIRST in
	// tar order so later hard links always name an earlier tar entry.
	type rebasedLink struct {
		rebased string
		order   int
	}
	needSpool := map[string]bool{}
	promoted := map[string]string{} // rebasedLinkPath -> origTarget
	repoint := map[string]string{}  // otherRebasedLinkPath -> firstRebasedLinkPath
	byOutside := map[string][]rebasedLink{}
	for _, meta := range idx.entries {
		if meta.Typeflag != tar.TypeLink {
			continue
		}
		rebased, ok := rebase(meta.Path)
		if !ok {
			continue
		}
		origTarget, tok, terr := cleanTarRel(meta.Linkname)
		if terr != nil || !tok {
			continue
		}
		for hops := 0; hops < maxSymlinkHops; hops++ {
			tm, exists := idx.entries[origTarget]
			if !exists || tm.Typeflag != tar.TypeLink {
				break
			}
			next, nok, nerr := cleanTarRel(tm.Linkname)
			if nerr != nil || !nok {
				break
			}
			origTarget = next
		}
		if _, inside := rebase(origTarget); !inside {
			needSpool[origTarget] = true
			byOutside[origTarget] = append(byOutside[origTarget], rebasedLink{rebased: rebased, order: meta.Order})
		}
	}
	for origTarget, links := range byOutside {
		sort.Slice(links, func(i, j int) bool {
			return links[i].order < links[j].order
		})
		promoted[links[0].rebased] = origTarget
		for _, other := range links[1:] {
			repoint[other.rebased] = links[0].rebased
		}
	}

	type spooled struct {
		path string
		size int64
		meta TarEntryMeta
	}
	spooledTargets := map[string]spooled{}
	defer func() {
		for _, s := range spooledTargets {
			_ = os.Remove(s.path)
		}
	}()

	srcFile, err := os.Open(srcTar) //nolint:gosec // controlled exported image tar
	if err != nil {
		return 0, fmt.Errorf("subtree tar open source: %w", err)
	}
	defer func() { _ = srcFile.Close() }()

	dstFile, err := os.Create(dstTar) //nolint:gosec // controlled temp tar
	if err != nil {
		return 0, fmt.Errorf("subtree tar create dest: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(dstTar)
		}
	}()
	tw := tar.NewWriter(dstFile)

	const maxSubtreeSpoolBytes int64 = 1 << 30 // 1 GiB cap on spooled outside hard-link targets
	var totalSpooled int64
	if len(needSpool) > 0 {
		// Pre-spool outside hard-link targets so an in-subtree link appearing
		// before its target in the source tar still resolves cleanly.
		pre := tar.NewReader(srcFile)
		for {
			hdr, err := pre.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar read: %w", err)
			}
			rel, ok, err := cleanTarRel(hdr.Name)
			if err != nil {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar: %w", err)
			}
			if !ok || !needSpool[rel] {
				continue
			}
			if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != 0 {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar: hardlink target /%s is not a regular file", rel)
			}
			remaining := maxSubtreeSpoolBytes - totalSpooled
			if hdr.Size > remaining {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar: spooled hardlink targets exceed %d bytes", maxSubtreeSpoolBytes)
			}
			tmp, err := os.CreateTemp(filepath.Dir(dstTar), "jerboa-subtree-*")
			if err != nil {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar spool %s: %w", rel, err)
			}
			n, copyErr := io.Copy(tmp, io.LimitReader(pre, remaining+1))
			closeErr := tmp.Close()
			if copyErr != nil || closeErr != nil || n > remaining {
				_ = os.Remove(tmp.Name())
				_ = tw.Close()
				_ = dstFile.Close()
				if n > remaining {
					return 0, fmt.Errorf("subtree tar: spooled hardlink targets exceed %d bytes", maxSubtreeSpoolBytes)
				}
				if copyErr != nil {
					return 0, fmt.Errorf("subtree tar spool %s: %w", rel, copyErr)
				}
				return 0, fmt.Errorf("subtree tar spool %s: %w", rel, closeErr)
			}
			totalSpooled += n
			spooledTargets[rel] = spooled{
				path: tmp.Name(),
				size: n,
				meta: TarEntryMeta{Mode: hdr.Mode, UID: hdr.Uid, GID: hdr.Gid, ModTime: hdr.ModTime},
			}
		}
		if _, err := srcFile.Seek(0, io.SeekStart); err != nil {
			_ = tw.Close()
			_ = dstFile.Close()
			return 0, fmt.Errorf("subtree tar rewind: %w", err)
		}
	}
	var count int64
	var rootEmitted bool
	tr := tar.NewReader(srcFile)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = tw.Close()
			_ = dstFile.Close()
			return 0, fmt.Errorf("subtree tar read: %w", err)
		}
		rel, ok, err := cleanTarRel(hdr.Name)
		if err != nil {
			_ = tw.Close()
			_ = dstFile.Close()
			return 0, fmt.Errorf("subtree tar: %w", err)
		}
		if !ok {
			// Preserve an explicit root "./" header when extracting "/".
			if want == "" && hdr.Typeflag == tar.TypeDir && !rootEmitted {
				outHdr := *hdr
				outHdr.Format = tar.FormatPAX
				outHdr.PAXRecords = nil
				outHdr.Name = "./"
				if err := tw.WriteHeader(&outHdr); err != nil {
					_ = tw.Close()
					_ = dstFile.Close()
					return 0, fmt.Errorf("subtree tar write root header: %w", err)
				}
				rootEmitted = true
			}
			continue
		}
		// Preserve the subtree directory's own mode and UID/GID as the volume root "./".
		if want != "" && rel == want && hdr.Typeflag == tar.TypeDir && !rootEmitted {
			outHdr := *hdr
			outHdr.Format = tar.FormatPAX
			outHdr.PAXRecords = nil
			outHdr.Name = "./"
			if err := tw.WriteHeader(&outHdr); err != nil {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar write root header: %w", err)
			}
			rootEmitted = true
			continue
		}
		if needSpool[rel] {
			continue
		}

		rebased, match := rebase(rel)
		if !match {
			continue
		}
		outHdr := *hdr
		outHdr.Format = tar.FormatPAX
		outHdr.PAXRecords = nil
		outHdr.Name = rebased
		if outHdr.Typeflag == tar.TypeDir {
			outHdr.Name = rebased + "/"
		}
		if outHdr.Typeflag == tar.TypeLink {
			if origTarget, isPromoted := promoted[rebased]; isPromoted {
				sp, ok := spooledTargets[origTarget]
				if !ok {
					_ = tw.Close()
					_ = dstFile.Close()
					return 0, fmt.Errorf("subtree tar: hardlink %s target %s missing", rebased, origTarget)
				}
				outHdr.Typeflag = tar.TypeReg
				outHdr.Linkname = ""
				outHdr.Size = sp.size
				outHdr.Mode = sp.meta.Mode
				outHdr.Uid = sp.meta.UID
				outHdr.Gid = sp.meta.GID
				if err := tw.WriteHeader(&outHdr); err != nil {
					_ = tw.Close()
					_ = dstFile.Close()
					return 0, fmt.Errorf("subtree tar write header %s: %w", rebased, err)
				}
				sf, err := os.Open(sp.path) //nolint:gosec // temp file created above
				if err != nil {
					_ = tw.Close()
					_ = dstFile.Close()
					return 0, fmt.Errorf("subtree tar open spooled %s: %w", rebased, err)
				}
				_, copyErr := io.Copy(tw, sf)
				_ = sf.Close()
				if copyErr != nil {
					_ = tw.Close()
					_ = dstFile.Close()
					return 0, fmt.Errorf("subtree tar copy spooled %s: %w", rebased, copyErr)
				}
				count++
				continue
			}
			if newTarget, isRepointed := repoint[rebased]; isRepointed {
				outHdr.Linkname = newTarget
			} else if origTarget, tok, terr := cleanTarRel(hdr.Linkname); terr == nil && tok {
				if rebasedTarget, inside := rebase(origTarget); inside {
					outHdr.Linkname = rebasedTarget
				}
			}
		}
		if err := tw.WriteHeader(&outHdr); err != nil {
			_ = tw.Close()
			_ = dstFile.Close()
			return 0, fmt.Errorf("subtree tar write header %s: %w", rebased, err)
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0 {
			if _, err := io.Copy(tw, tr); err != nil {
				_ = tw.Close()
				_ = dstFile.Close()
				return 0, fmt.Errorf("subtree tar copy %s: %w", rebased, err)
			}
		}
		count++
	}
	if err := tw.Close(); err != nil {
		_ = dstFile.Close()
		return 0, fmt.Errorf("subtree tar close writer: %w", err)
	}
	if err := dstFile.Close(); err != nil {
		return 0, fmt.Errorf("subtree tar close file: %w", err)
	}
	if count == 0 && !rootEmitted {
		return 0, fmt.Errorf("%w: no files found under --src %q in the image", ErrSubtreeNotFound, srcSubtree)
	}
	committed = true
	return count, nil
}
