//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/recipe"
	"github.com/AitorConS/jerboa/internal/sbom"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

// SetImageStore attaches the daemon's image store, enabling image resolution
// for VM.Run as well as the Image.List and Image.Remove RPCs. Call once after
// NewServer, before Serve.
func (s *Server) SetImageStore(store *image.Store) {
	s.imgStore = store
}

// EnableBurrow turns on Image.Build and Volume.Seed, which make Burrow file
// systems with the burrow tool run by fn.
func (s *Server) EnableBurrow(fn image.BurrowFunc) {
	s.burrow = fn
}

// EnableRecipes records every build as a disk recipe in store, its chunks
// stored by digest, so the image can be pushed to a registry.
func (s *Server) EnableRecipes(store *cas.Store) {
	s.recipes = store
}

// handleVolumeSeed reads a streamed build context and populates the requested
// volume's disk with a Burrow file system built from those files. The
// response (or error) is written directly to conn; the connection is consumed
// and not reused afterwards (mirrors handleBuild).
func (s *Server) handleVolumeSeed(ctx context.Context, params json.RawMessage, stream io.Reader, conn net.Conn, reqID int64) {
	var p api.VolumeSeedParams
	if err := json.Unmarshal(params, &p); err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()})
		return
	}
	if p.VolumeName == "" || p.DiskPath == "" || p.Label == "" {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "volume_name, disk_path, and label are required"})
		return
	}
	if s.volStore == nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32601, Message: "method not found: Volume.Seed (volume store disabled)"})
		return
	}

	if p.Image != "" {
		s.handleVolumeSeedFromImage(ctx, p, stream, conn, reqID)
		return
	}

	// The disk to seed is the daemon's own volume: seeding truncates the file,
	// so a client-supplied path is never written. Legacy volumes outside the
	// store are moved in with 'jerboa volume migrate'.
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if _, busy := s.seedingVols[p.VolumeName]; busy {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("volume %q is already being seeded", p.VolumeName)})
		return
	}
	vol, err := s.volStore.Get(p.VolumeName)
	if err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf(
			"volume %q not found; create the volume first with 'jerboa volume create %s'", p.VolumeName, p.VolumeName)})
		return
	}
	if p.DiskPath != "" && filepath.Clean(p.DiskPath) != filepath.Clean(vol.DiskPath) {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "disk_path does not match the requested volume"})
		return
	}
	diskPath := vol.DiskPath

	// Seeding writes a filesystem into an existing disk image; it never creates the
	// backing file. Require it to exist so a typo'd name or an unseeded create fails
	// with a clear message instead of erroring deep inside burrow.
	if info, statErr := os.Stat(diskPath); statErr != nil || info.IsDir() {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf(
			"volume disk %q not found; create the volume first with 'jerboa volume create %s'", diskPath, p.VolumeName)})
		return
	}

	if err := s.volumeUnused(diskPath); err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: err.Error()})
		return
	}
	if s.burrow == nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32601, Message: "method not found: Volume.Seed (seeding disabled)"})
		return
	}

	tmpDir, err := os.MkdirTemp("", "jerboa-seed-ctx-*")
	if err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "create seed context dir: " + err.Error()})
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	files, err := extractBuildContext(stream, tmpDir)
	if err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "extract seed context: " + err.Error()})
		return
	}

	// Seeding runs burrow over the whole volume while holding resourceMu: a
	// client that goes away ends it, as it does a build.
	ctx, cancel, drained := watchHangup(ctx, stream, conn)
	defer cancel()
	if len(files) == 0 {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "seed context is empty"})
		return
	}

	if err := volume.SeedBurrow(ctx, diskPath, p.Label, tmpDir, p.SizeBytes, s.burrowSeed); err != nil {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: err.Error()})
		return
	}

	// extractBuildContext stops at the tar's EOF; drain the client's frame
	// terminator before responding so its write does not race the connection
	// close (broken pipe) — the same reason handleBuild drains.
	<-drained

	var size int64
	if st, statErr := os.Stat(diskPath); statErr == nil {
		size = st.Size()
	}
	resp := api.Response{JSONRPC: "2.0", ID: reqID}
	raw, mErr := json.Marshal(api.VolumeSeedResult{DiskPath: diskPath, SizeBytes: size})
	if mErr != nil {
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "marshal result: " + mErr.Error()})
		return
	}
	resp.Result = raw
	_ = json.NewEncoder(conn).Encode(resp)
}

// handleVolumeSeedFromImage populates an existing volume from a subtree of a
// stored image. It holds resourceMu only for the initial store lookup/pin and
// the final write to the volume disk so slow exports do not block unrelated
// lifecycle calls, and writes temporary tars under the daemon's own pin
// directory (swept on startup) after checking available disk space.
func (s *Server) handleVolumeSeedFromImage(ctx context.Context, p api.VolumeSeedParams, stream io.Reader, conn net.Conn, reqID int64) {
	if s.imgStore == nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32601, Message: "method not found: Volume.Seed (image store disabled)"})
		return
	}
	if !strings.HasPrefix(p.Image, "sha256:") {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("volume seed image must be a sha256 digest, got %q", p.Image)})
		return
	}
	if s.burrow == nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32601, Message: "method not found: Volume.Seed (seeding disabled)"})
		return
	}

	var (
		diskPath string
		imgPin   *diskPin
	)
	prepCode, prepErr := func() (int, error) {
		s.resourceMu.Lock()
		defer s.resourceMu.Unlock()
		vol, err := s.volStore.Get(p.VolumeName)
		if err != nil {
			return -32602, fmt.Errorf("volume %q not found; create the volume first with 'jerboa volume create %s'", p.VolumeName, p.VolumeName)
		}
		if p.DiskPath != "" && filepath.Clean(p.DiskPath) != filepath.Clean(vol.DiskPath) {
			return -32602, fmt.Errorf("disk_path does not match the requested volume")
		}
		if info, statErr := os.Stat(vol.DiskPath); statErr != nil || info.IsDir() {
			return -32602, fmt.Errorf("volume disk %q not found; create the volume first with 'jerboa volume create %s'", vol.DiskPath, p.VolumeName)
		}
		if err := s.volumeUnused(vol.DiskPath); err != nil {
			return -32000, err
		}
		if _, busy := s.seedingVols[p.VolumeName]; busy {
			return -32000, fmt.Errorf("volume %q is already being seeded", p.VolumeName)
		}
		_, imgDisk, err := s.imgStore.Get(p.Image)
		if err != nil {
			return -32000, fmt.Errorf("seed image %s: %w", p.Image, err)
		}
		pin, err := startPinImageDisk(s.imagePinsRoot(), imgDisk)
		if err != nil {
			return -32000, fmt.Errorf("pin seed image %s: %w", p.Image, err)
		}
		if s.seedingVols == nil {
			s.seedingVols = make(map[string]struct{})
		}
		s.seedingVols[p.VolumeName] = struct{}{}
		diskPath = vol.DiskPath
		imgPin = pin
		return 0, nil
	}()
	if prepErr != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: prepCode, Message: prepErr.Error()})
		return
	}
	defer func() {
		s.resourceMu.Lock()
		delete(s.seedingVols, p.VolumeName)
		s.resourceMu.Unlock()
	}()

	ctx, cancel, drained := watchHangup(ctx, stream, conn)
	defer cancel()

	pinnedImg, unpinImg, err := imgPin.finish()
	if err != nil {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("pin seed image %s: %v", p.Image, err)})
		return
	}
	defer unpinImg()

	// Keep scratch exports in the daemon's own pin root (on the image store's
	// filesystem and swept on daemon restart) instead of a small /tmp tmpfs.
	scratchBase := s.imagePinsRoot()
	if scratchBase != "" {
		if mkErr := os.MkdirAll(scratchBase, 0o700); mkErr != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "create seed scratch root: " + mkErr.Error()})
			return
		}
	}
	workDir, err := os.MkdirTemp(scratchBase, "seed-*")
	if err != nil {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "create seed scratch dir: " + err.Error()})
		return
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	// Check free space on the scratch filesystem before exporting a large image.
	if st, statErr := os.Stat(pinnedImg); statErr == nil && st.Size() > 0 {
		if _, free := statfsSpace(workDir); free > 0 && free < st.Size()*2 {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{
				Code:    -32000,
				Message: fmt.Sprintf("insufficient free space to export seed image (%d bytes available, need at least %d bytes)", free, st.Size()*2),
			})
			return
		}
	}

	srcSubtree := p.Src
	if srcSubtree == "" {
		srcSubtree = "/"
	}
	var (
		seedSource string
		seedFn     volume.BurrowSeeder
		warnings   []string
	)
	if image.BurrowSupportsTar(ctx, s.burrow) {
		ex, err := image.ExportTempInDir(ctx, s.burrow, pinnedImg, workDir)
		if err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("export seed image: %v", err)})
			return
		}
		defer func() { _ = ex.Close() }()
		subTar := filepath.Join(workDir, "subtree.tar")
		if _, err := image.SubtreeTar(ex.TarPath, srcSubtree, subTar); err != nil {
			<-drained
			code := -32000
			if errors.Is(err, image.ErrSubtreeNotFound) || errors.Is(err, image.ErrSubtreeNotDir) {
				code = -32602
			}
			s.writeError(conn, reqID, &api.RPCError{Code: code, Message: err.Error()})
			return
		}
		seedSource = subTar
		seedFn = s.burrowSeedTar
	} else {
		warnings = append(warnings, "installed burrow does not support tar export; volume seed fell back to directory extraction and did not preserve per-file ownership or exact modes")
		ex, err := image.ExtractTempInDir(ctx, s.burrow, pinnedImg, workDir)
		if err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("extract seed image: %v", err)})
			return
		}
		defer func() { _ = ex.Close() }()
		hostSub, _, err := image.ResolveInRoot(ex.Dir, srcSubtree)
		if err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("no files found under --src %q in the image: %v", srcSubtree, err)})
			return
		}
		info, err := os.Stat(hostSub)
		if err != nil || !info.IsDir() {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("--src %q is not a directory in the image", srcSubtree)})
			return
		}
		entries, err := os.ReadDir(hostSub)
		if err != nil || len(entries) == 0 {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("no files found under --src %q in the image", srcSubtree)})
			return
		}
		seedSource = hostSub
		seedFn = s.burrowSeed
	}

	// Re-acquire resourceMu only while truncating and writing the volume disk.
	seedCode, seedErr := func() (int, error) {
		s.resourceMu.Lock()
		defer s.resourceMu.Unlock()
		vol, err := s.volStore.Get(p.VolumeName)
		if err != nil {
			return -32602, fmt.Errorf("volume %q was removed during seed", p.VolumeName)
		}
		if filepath.Clean(vol.DiskPath) != filepath.Clean(diskPath) {
			return -32602, fmt.Errorf("volume %q path changed during seed", p.VolumeName)
		}
		if err := s.volumeUnused(diskPath); err != nil {
			return -32000, err
		}
		if err := volume.SeedBurrow(ctx, diskPath, p.Label, seedSource, p.SizeBytes, seedFn); err != nil {
			return -32000, err
		}
		return 0, nil
	}()
	if seedErr != nil {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: seedCode, Message: seedErr.Error()})
		return
	}
	<-drained
	var size int64
	if st, statErr := os.Stat(diskPath); statErr == nil {
		size = st.Size()
	}
	resp := api.Response{JSONRPC: "2.0", ID: reqID}
	raw, mErr := json.Marshal(api.VolumeSeedResult{DiskPath: diskPath, SizeBytes: size, Warnings: warnings})
	if mErr != nil {
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "marshal result: " + mErr.Error()})
		return
	}
	resp.Result = raw
	_ = json.NewEncoder(conn).Encode(resp)
}

// handleImageList returns the manifests held in the daemon's image store.
func (s *Server) handleImageList() (any, *api.RPCError) {
	if s.imgStore == nil {
		return nil, &api.RPCError{Code: -32601, Message: "method not found: Image.List (image store disabled)"}
	}
	manifests, err := s.imgStore.List()
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	out := make([]api.ImageManifestResult, len(manifests))
	for i, m := range manifests {
		out[i] = s.imageManifestResult(m)
	}
	return out, nil
}

const imagePinsDirName = ".jerboa-pins"

// imagePinsRoot returns the daemon-owned directory inside the image store used
// for temporary disk pins. Because it lives on the same filesystem as the
// stored disks, os.Link succeeds without copying and a single RemoveAll on
// daemon startup reclaims anything left behind by a killed daemon.
func (s *Server) imagePinsRoot() string {
	if s.imgStore == nil || s.imgStore.Root() == "" {
		return ""
	}
	return filepath.Join(s.imgStore.Root(), imagePinsDirName)
}

// sweepImagePins removes any leftover disk-pin directories left behind if a
// previous daemon was killed mid-build or mid-inspect.
func (s *Server) sweepImagePins() {
	root := s.imagePinsRoot()
	if root == "" {
		return
	}
	if err := os.RemoveAll(root); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("sweep image pins", "path", root, "err", err)
	}
}

// diskPin holds either a completed hard-link pin or an open file handle to the
// source disk so the slow copy fallback (when hard links are unsupported) can
// run after resourceMu is released without racing against Image.Remove.
type diskPin struct {
	dir  string
	path string
	src  *os.File
}

// startPinImageDisk pins diskPath while the caller holds resourceMu. On
// filesystems supporting hard links it creates the link immediately; otherwise
// it opens diskPath (pinning the inode/handle) so finish() can copy the bytes
// after resourceMu is released.
func startPinImageDisk(pinRoot, diskPath string) (*diskPin, error) {
	return startPinImageDiskWithLink(pinRoot, diskPath, os.Link)
}

func startPinImageDiskWithLink(pinRoot, diskPath string, linkFn func(string, string) error) (*diskPin, error) {
	baseDir := pinRoot
	if baseDir == "" {
		baseDir = filepath.Dir(diskPath)
	} else if err := os.MkdirAll(baseDir, 0o700); err != nil {
		baseDir = filepath.Dir(diskPath)
	}
	dir, err := os.MkdirTemp(baseDir, "pin-*")
	if err != nil {
		return nil, fmt.Errorf("pin image disk: %w", err)
	}
	pinned := filepath.Join(dir, filepath.Base(diskPath))
	if err := linkFn(diskPath, pinned); err == nil {
		return &diskPin{dir: dir, path: pinned}, nil
	}
	src, err := os.Open(diskPath) //nolint:gosec // controlled image store path
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("pin image disk: %w", err)
	}
	return &diskPin{dir: dir, path: pinned, src: src}, nil
}

// finish completes any pending copy fallback outside resourceMu and returns the
// pinned disk path plus a cleanup function.
func (p *diskPin) finish() (string, func(), error) {
	cleanup := func() { _ = os.RemoveAll(p.dir) }
	if p.src == nil {
		return p.path, cleanup, nil
	}
	src := p.src
	p.src = nil
	dst, err := os.Create(p.path) //nolint:gosec // controlled temp path
	if err != nil {
		_ = src.Close()
		cleanup()
		return "", nil, fmt.Errorf("pin image disk: %w", err)
	}
	_, copyErr := io.Copy(dst, src)
	closeSrcErr := src.Close()
	closeDstErr := dst.Close()
	if copyErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("pin image disk: %w", copyErr)
	}
	if closeDstErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("pin image disk: %w", closeDstErr)
	}
	if closeSrcErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("pin image disk: %w", closeSrcErr)
	}
	return p.path, cleanup, nil
}

// validateBaseRef bounds and validates the human-readable base_ref supplied by
// a build client before it is stored in Manifest.Base.Ref and the image SBOM.
func validateBaseRef(ref string) error {
	if ref == "" {
		return nil
	}
	if len(ref) > 256 {
		return fmt.Errorf("base_ref exceeds 256 bytes")
	}
	if strings.TrimSpace(ref) != ref {
		return fmt.Errorf("base_ref %q must not have leading or trailing whitespace", ref)
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '"' || r == '\'' || r == '\\' {
			return fmt.Errorf("base_ref %q contains invalid character %q", ref, r)
		}
	}
	return nil
}

// handleImageGet returns the manifest for a single reference. The in-image
// kernel manifest (program, args, env, user, cwd, fork) is only read via burrow
// when include_kernel is true, keeping hot paths like run and sign lock- and
// subprocess-free.
func (s *Server) handleImageGet(ctx context.Context, params json.RawMessage) (any, *api.RPCError) {
	if s.imgStore == nil {
		return nil, &api.RPCError{Code: -32601, Message: "method not found: Image.Get (image store disabled)"}
	}
	var p struct {
		Ref           string `json:"ref"`
		IncludeKernel bool   `json:"include_kernel,omitempty"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	var (
		m   image.Manifest
		pin *diskPin
		err error
	)
	func() {
		s.resourceMu.Lock()
		defer s.resourceMu.Unlock()
		var diskPath string
		m, diskPath, err = s.imgStore.Get(p.Ref)
		if err != nil || !p.IncludeKernel || s.burrow == nil || diskPath == "" {
			return
		}
		pin, err = startPinImageDisk(s.imagePinsRoot(), diskPath)
	}()
	if errors.Is(err, image.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return nil, &api.RPCError{Code: api.CodeNotFound, Message: err.Error()}
	}
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	res := s.imageManifestResult(m)
	if pin != nil {
		pinnedDisk, unpin, perr := pin.finish()
		if perr != nil {
			return nil, &api.RPCError{Code: -32000, Message: perr.Error()}
		}
		defer unpin()
		kctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		km, kerr := image.ReadKernelManifest(kctx, s.burrow, pinnedDisk)
		if kerr != nil {
			return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf("read kernel manifest: %v", kerr)}
		}
		proc := km.Process()
		res.Program = km.Program
		res.Args = km.Args
		res.Env = km.Env
		res.Cwd = proc.Cwd
		res.User = proc.User
		res.Fork = proc.Fork
	}
	return res, nil
}

// handleImageRemove deletes a name:tag (or sha) reference from the store.
func (s *Server) handleImageRemove(params json.RawMessage) (any, *api.RPCError) {
	if s.imgStore == nil {
		return nil, &api.RPCError{Code: -32601, Message: "method not found: Image.Remove (image store disabled)"}
	}
	var p struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	// The check below and the removal are one step: VM.Run and snapshot
	// restore register their VMs under resourceMu too, so no VM can be
	// created on the image between the two.
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	// Refuse to remove an image that a VM still references, like `docker rmi`:
	// a VM would be left naming an image that no longer exists. A VM is
	// affected when the removal drops the tag it runs, or the disk it runs
	// by digest; another tag of the same disk can go.
	if s.mgr != nil {
		if plan, err := s.imgStore.PlanRemove(p.Ref); err == nil {
			for _, v := range s.mgr.List() {
				ref := v.Cfg.ImageRef
				if ref == "" {
					continue
				}
				digest, tag, err := s.imgStore.ResolveRef(ref)
				if err != nil || digest != plan.Digest {
					continue
				}
				// A VM run by name records the disk's digest as its
				// reference and the name it was run by apart: that name is
				// the tag it uses.
				if tag == "" && v.Cfg.ImageName != "" {
					if d, t, err := s.imgStore.ResolveRef(v.Cfg.ImageName); err == nil && d == digest {
						tag = t
					}
				}
				if !plan.RemovesDisk && (tag == "" || !slices.Contains(plan.Tags, tag)) {
					continue
				}
				name := v.Cfg.Name
				if name == "" {
					name = v.ID
				}
				return nil, &api.RPCError{Code: -32000, Message: fmt.Sprintf(
					"image %q is in use by VM %s (%s); remove the VM first", p.Ref, name, v.GetState())}
			}
		}
	}
	if err := s.imgStore.Remove(p.Ref); err != nil {
		// The store's "image store remove: <ref> not found" is plumbing:
		// say it as every other missing resource is said.
		if errors.Is(err, image.ErrNotFound) {
			return nil, &api.RPCError{Code: api.CodeNotFound, Message: fmt.Sprintf("image %q not found", p.Ref)}
		}
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return map[string]string{"status": "ok"}, nil
}

// imageManifestResult converts a stored manifest to its wire representation.
func (s *Server) imageManifestResult(m image.Manifest) api.ImageManifestResult {
	var base *api.BaseImageResult
	if m.Base != nil {
		base = &api.BaseImageResult{
			Ref:        m.Base.Ref,
			DiskDigest: m.Base.DiskDigest,
		}
	}
	return api.ImageManifestResult{
		StoredSize:   s.imageStoredSize(m.DiskDigest),
		Name:         m.Name,
		Architecture: m.Architecture, Platform: m.Platform, Packages: m.Packages,
		Base:       base,
		Tag:        m.Tag,
		DiskDigest: m.DiskDigest,
		DiskSize:   m.DiskSize,
		Created:    m.Created.UTC().Format("2006-01-02T15:04:05Z07:00"),
		Layout:     m.Layout,
		Memory:     m.Config.Memory,
		CPUs:       m.Config.CPUs,
		Ports:      m.Config.Ports,
		MinDisk:    m.Config.MinDiskSize,
		Kernel:     m.Kernel,
		Recipe:     m.Recipe,
	}
}

// imageStoredSize is the space the image with disk digest occupies in the
// store, measured as `jerboa system df` measures it: allocated blocks, since
// the disk is sparse and its length (DiskSize) includes the room the guest
// may write into. 0 when it cannot be measured.
func (s *Server) imageStoredSize(digest string) int64 {
	sha, ok := cas.ParseDigest(digest)
	if !ok || s.imgStore == nil {
		return 0
	}
	return fileUsage(filepath.Join(s.imgStore.Root(), sha))
}

// handleBuild reads a streamed build context, makes a Burrow disk image of it
// for the Rust kernel, and stores it. The response (or error) is written
// directly to conn; the connection is consumed and not reused afterwards.
func (s *Server) handleBuild(ctx context.Context, params json.RawMessage, stream io.Reader, conn net.Conn, reqID int64) {
	var p api.BuildParams
	if err := json.Unmarshal(params, &p); err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()})
		return
	}
	if s.imgStore == nil || s.burrow == nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32601, Message: "method not found: Image.Build (image build disabled)"})
		return
	}

	tmpDir, err := os.MkdirTemp("", "jerboa-build-ctx-*")
	if err != nil {
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "create build context dir: " + err.Error()})
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	files, err := extractBuildContext(stream, tmpDir)
	if err != nil {
		// The client is still sending: closing with its data unread would
		// reset the connection, and Windows then discards this error before
		// the client reads it.
		drain(stream)
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "extract build context: " + err.Error()})
		return
	}

	// Assembling the image can take minutes. A client that goes away (Ctrl-C,
	// a killed CLI, a lost connection) ends it: otherwise burrow runs on, with
	// the staged tree and the image on disk, for a reply nobody reads.
	ctx, cancel, drained := watchHangup(ctx, stream, conn)
	defer cancel()

	// A CLI from before the Rust kernel sends no kernel; one that asks for
	// another kernel, or for the C kernel's compact layout, is refused.
	if p.Kernel != "" && p.Kernel != image.KernelJerboa {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("unknown kernel %q: Jerboa builds images for the jerboa kernel only", p.Kernel)})
		return
	}
	if p.Layout != image.LayoutStandard {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("layout %q was for the C kernel, which Jerboa no longer runs: build without --layout", p.Layout)})
		return
	}

	var (
		binaryPath string
		pkgFiles   []pkg.File
		baseDir    string
		baseTar    string
		baseDigest string
		baseRef    string
	)
	programPath := p.ProgramPath
	entrypoint := p.Entrypoint
	args := p.Args
	env := p.Env
	user := p.User
	cwd := p.Cwd
	fork := p.Fork
	memory := p.Memory
	cpus := p.CPUs
	ports := p.Ports
	diskSize := p.DiskSize
	platform := p.Platform

	if p.BaseImage != "" {
		if !strings.HasPrefix(p.BaseImage, "sha256:") {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: fmt.Sprintf("base_image must be a sha256 digest, got %q", p.BaseImage)})
			return
		}
		if err := validateBaseRef(p.BaseRef); err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
			return
		}
		// Hold resourceMu only for the store lookup and hard-link pin so slow
		// burrow exports do not block unrelated VM start/stop/remove calls.
		var (
			baseManifest image.Manifest
			basePin      *diskPin
			baseKM       image.KernelManifest
			baseCleanup  func() error
		)
		baseCode, baseErr := func() (int, error) {
			s.resourceMu.Lock()
			defer s.resourceMu.Unlock()
			var baseDisk string
			var err error
			baseManifest, baseDisk, err = s.imgStore.Get(p.BaseImage)
			if err != nil {
				return -32000, fmt.Errorf("base image %s: %w", p.BaseImage, err)
			}
			if platform != "" && baseManifest.Platform != "" && platform != baseManifest.Platform {
				return -32602, fmt.Errorf("base image platform %s conflicts with requested %s", baseManifest.Platform, platform)
			}
			if platform == "" {
				platform = baseManifest.Platform
			}
			basePin, err = startPinImageDisk(s.imagePinsRoot(), baseDisk)
			if err != nil {
				return -32000, fmt.Errorf("pin base image %s: %w", p.BaseImage, err)
			}
			return 0, nil
		}()
		if baseErr != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: baseCode, Message: baseErr.Error()})
			return
		}
		pinnedBase, unpinBase, err := basePin.finish()
		if err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("pin base image %s: %v", p.BaseImage, err)})
			return
		}
		defer unpinBase()
		if image.BurrowSupportsTar(ctx, s.burrow) {
			ex, err := image.ExportTemp(ctx, s.burrow, pinnedBase)
			if err != nil {
				<-drained
				s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("export base image: %v", err)})
				return
			}
			baseTar = ex.TarPath
			baseKM = ex.KernelManifest
			baseCleanup = ex.Close
		} else {
			ex, err := image.ExtractTemp(ctx, s.burrow, pinnedBase)
			if err != nil {
				<-drained
				s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("extract base image: %v", err)})
				return
			}
			baseDir = ex.Dir
			baseKM = ex.KernelManifest
			baseCleanup = ex.Close
		}
		defer func() { _ = baseCleanup() }()
		baseDigest = baseManifest.DiskDigest
		baseRef = p.BaseRef

		if p.Program != "" {
			binaryPath, pkgFiles, err = splitProgram(files, p.Program)
			if err != nil {
				<-drained
				s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
				return
			}
			valProg := programPath
			if valProg == "" {
				valProg = baseKM.Program
			}
			if baseTar != "" {
				if _, err := pkg.ValidateImageWithBaseTar(binaryPath, valProg, baseTar, true, pkgFiles, platform); err != nil {
					<-drained
					s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
					return
				}
			} else if _, err := pkg.ValidateImageWithBase(binaryPath, valProg, baseDir, true, pkgFiles, platform); err != nil {
				<-drained
				s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
				return
			}
		} else {
			pkgFiles = files
		}
		if programPath == "" && binaryPath == "" {
			programPath = baseKM.Program
		}
		if programPath == "" && binaryPath == "" {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "build: base image has no program and build provided none"})
			return
		}
		if entrypoint == "" && len(args) == 0 && !p.ArgsOverride {
			args = baseKM.Args
		}
		baseEnv, err := baseKM.EnvMap()
		if err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: fmt.Sprintf("base image env: %v", err)})
			return
		}
		mergedEnv := make(map[string]string, len(baseEnv)+len(env))
		for k, v := range baseEnv {
			mergedEnv[k] = v
		}
		for k, v := range env {
			mergedEnv[k] = v
		}
		env = mergedEnv
		baseProc := baseKM.Process()
		if user == "" {
			user = baseProc.User
		}
		if cwd == "" {
			cwd = baseProc.Cwd
		}
		if fork == 0 && !p.ForkOverride {
			fork = baseProc.Fork
		}
		if memory == "" {
			memory = baseManifest.Config.Memory
		}
		if cpus == 0 {
			cpus = baseManifest.Config.CPUs
		}
		if len(ports) == 0 && !p.PortsOverride {
			ports = baseManifest.Config.Ports
		}
		if diskSize == "" && baseManifest.Config.MinDiskSize > 0 {
			diskSize = strconv.FormatInt(baseManifest.Config.MinDiskSize, 10)
		}
	} else {
		binaryPath, pkgFiles, err = splitProgram(files, p.Program)
		if err != nil {
			// extractBuildContext stops at the tar's EOF, leaving the frame
			// terminator unread; drain it so the client's stream close does not race
			// the connection closing (broken pipe) before it reads this error.
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
			return
		}

		if _, err := pkg.ValidateImage(binaryPath, programPath, pkgFiles, platform); err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
			return
		}
	}
	if len(p.SBOM) > 0 {
		if err := sbom.Check(p.SBOM); err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: err.Error()})
			return
		}
	}
	var created time.Time
	if p.Created != "" {
		created, err = time.Parse(time.RFC3339, p.Created)
		if err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32602, Message: "invalid created time: " + err.Error()})
			return
		}
	}
	builder := image.NewBuilder(s.imgStore)
	if s.recipes != nil {
		builder.WithRecorder(recipe.Recorder{Store: s.recipes})
	}
	var warnings []string
	m, err := builder.Build(ctx, image.BuildConfig{
		Name:        p.Name,
		Platform:    platform,
		Packages:    p.Packages,
		Tag:         p.Tag,
		BinaryPath:  binaryPath,
		BaseDir:     baseDir,
		BaseTar:     baseTar,
		BaseRef:     baseRef,
		BaseDigest:  baseDigest,
		ProgramPath: programPath,
		BurrowRun:   s.burrow,
		Memory:      memory,
		CPUs:        cpus,
		PkgFiles:    pkgFiles,
		Entrypoint:  entrypoint,
		Args:        args,
		Env:         env,
		Process:     image.Process{User: user, Cwd: cwd, Fork: fork},
		Templates:   p.Templates,
		Port:        p.Port,
		Ports:       ports,
		DiskSize:    diskSize,
		Created:     created,
		Output:      io.Discard,
		Warn:        func(w string) { warnings = append(warnings, w) },
	})
	if err != nil {
		<-drained
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: err.Error()})
		return
	}
	if len(p.SBOM) > 0 {
		if err := s.imgStore.SetSBOM(m.DiskDigest, p.SBOM); err != nil {
			<-drained
			s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: err.Error()})
			return
		}
	}

	// extractBuildContext stopped at the tar's EOF, but the client's frame
	// terminator (written by FrameWriter.Close after the last tar byte) is still
	// in flight. Drain it before responding so the client's terminator write does
	// not race the connection close (broken pipe) — the same reason the error
	// paths above drain.
	<-drained

	resp := api.Response{JSONRPC: "2.0", ID: reqID}
	result := s.imageManifestResult(m)
	result.Warnings = warnings
	raw, mErr := json.Marshal(result)
	if mErr != nil {
		s.writeError(conn, reqID, &api.RPCError{Code: -32000, Message: "marshal result: " + mErr.Error()})
		return
	}
	resp.Result = raw
	_ = json.NewEncoder(conn).Encode(resp)

	// A rebuild moved the tag to a new image; drop the one it replaced unless
	// a VM still boots from it. Done after replying so the client never waits.
	s.pruneImages()
}

// pruneImages removes store images that no tag points to any more, keeping
// every image a VM was created from. It holds resourceMu so a VM being
// created from an image cannot race its removal.
func (s *Server) pruneImages() {
	if s.imgStore == nil {
		return
	}
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	var vms []*vm.VM
	if s.mgr != nil {
		vms = s.mgr.List()
	}
	inUse := vm.ImageDigestsInUse(vms)
	removed, err := s.imgStore.PruneUnreferenced(func(d string) bool { return inUse[d] })
	if err != nil {
		slog.Warn("image store: prune unreferenced images", "err", err)
	}
	if len(removed) > 0 {
		slog.Info("image store: removed unreferenced images", "count", len(removed))
	}
	s.pruneRecipeBlobs()
}

// recipeBlobGrace protects blobs a build in progress has stored but not yet
// referenced from a recipe.
const recipeBlobGrace = time.Hour

// pruneRecipeBlobs removes stored blobs that no remaining image's recipe uses.
func (s *Server) pruneRecipeBlobs() {
	if s.recipes == nil {
		return
	}
	images, err := s.imgStore.List()
	if err != nil {
		slog.Warn("blob store: list images", "err", err)
		return
	}
	keep := map[string]bool{}
	for _, m := range images {
		if m.Recipe == "" || keep[m.Recipe] {
			continue
		}
		keep[m.Recipe] = true
		r, err := recipe.Load(s.recipes, m.Recipe)
		if err != nil {
			// Keep what can still be found rather than guess.
			slog.Warn("blob store: unreadable recipe; skipping prune", "image", m.Ref(), "err", err)
			return
		}
		for _, b := range r.Blobs {
			keep[b.Digest] = true
		}
	}
	removed, err := s.recipes.Prune(func(d string) bool { return keep[d] }, recipeBlobGrace)
	if err != nil {
		slog.Warn("blob store: prune", "err", err)
	}
	if len(removed) > 0 {
		slog.Info("blob store: removed unused blobs", "count", len(removed))
	}
}

// handleImageRecipe returns the recipe an image tag was built from.
func (s *Server) handleImageRecipe(params json.RawMessage) (any, *api.RPCError) {
	if s.imgStore == nil || s.recipes == nil {
		return nil, &api.RPCError{Code: -32601, Message: "method not found: Image.Recipe (recipes disabled)"}
	}
	var p struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	m, _, err := s.imgStore.Resolve(p.Ref)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	if m.Recipe == "" {
		return nil, &api.RPCError{Code: -32000, Message: p.Ref + " has no recipe; rebuild it with this daemon"}
	}
	data, err := s.recipes.ReadBytes(m.Recipe)
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return json.RawMessage(data), nil
}

// handleImageSBOM returns the software bill of materials stored with an image.
func (s *Server) handleImageSBOM(params json.RawMessage) (any, *api.RPCError) {
	if s.imgStore == nil {
		return nil, &api.RPCError{Code: -32601, Message: "method not found: Image.SBOM (image store disabled)"}
	}
	var p struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	data, err := s.imgStore.SBOM(p.Ref)
	if errors.Is(err, image.ErrNoSBOM) {
		return nil, &api.RPCError{Code: -32000, Message: p.Ref + " has no SBOM: it was pulled unsigned (a pulled image keeps the SBOM its publisher signed), or pulled or built by an older daemon; pull or rebuild it with this daemon"}
	}
	if err != nil {
		return nil, &api.RPCError{Code: -32000, Message: err.Error()}
	}
	return json.RawMessage(data), nil
}

// extractBuildContext untars stream into dir and returns the extracted files as
// pkg.File entries (HostPath = on-disk location, GuestPath = tar path). It
// rejects entries that escape dir.
// maxBuildContextBytes caps the total size of an extracted build/seed context
// written to the daemon's temp directory. The per-frame limit in the framing
// layer bounds a single chunk, but not the cumulative stream, so without this an
// authenticated or local client could exhaust the daemon's disk. It is a var so
// tests can lower it and a future flag can raise it.
var maxBuildContextBytes int64 = 4 << 30 // 4 GiB

// maxBuildContextEntries caps how many tar entries a build or seed context may
// hold. Directories, empty files and skipped entry types write no content, so
// the byte budget alone let a client send entries without end, each costing a
// directory, an inode or an element of the returned slice. A large Node
// project's node_modules holds a few hundred thousand entries. A var so tests
// can lower it.
var maxBuildContextEntries = 1_000_000

// tarHeaderCost is what every entry is charged against maxBuildContextBytes,
// whatever its content: the size of a tar header block.
const tarHeaderCost = 512

func extractBuildContext(stream io.Reader, dir string) ([]pkg.File, error) {
	tr := tar.NewReader(stream)
	var files []pkg.File
	remaining := maxBuildContextBytes
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar: %w", err)
		}
		if entries++; entries > maxBuildContextEntries {
			return nil, fmt.Errorf("build context has more than %d entries; send fewer files (for a build, leave generated or dependency directories out with .unignore)", maxBuildContextEntries)
		}
		if remaining -= tarHeaderCost; remaining < 0 {
			return nil, fmt.Errorf("build context exceeds the %d byte limit", maxBuildContextBytes)
		}
		if err := pkg.CheckGuestPath(hdr.Name); err != nil {
			return nil, err
		}
		guestPath := filepath.ToSlash(filepath.Clean("/" + strings.TrimSuffix(hdr.Name, "/")))
		switch hdr.Typeflag {
		case tar.TypeDir:
			dest, err := safeJoin(dir, guestPath)
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return nil, fmt.Errorf("mkdir %s: %w", hdr.Name, err)
			}
			files = append(files, pkg.File{GuestPath: strings.TrimPrefix(guestPath, "/"), IsDir: true})
		case tar.TypeReg:
			dest, err := safeJoin(dir, guestPath)
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return nil, fmt.Errorf("mkdir for %s: %w", hdr.Name, err)
			}
			if previous, err := os.Open(dest); err == nil {
				h := sha256.New()
				_, readErr := io.Copy(h, previous)
				previous.Close()
				if readErr != nil {
					return nil, fmt.Errorf("read image build upload: %w", readErr)
				}
				old := h.Sum(nil)
				h.Reset()
				n, readErr := io.Copy(h, io.LimitReader(tr, remaining+1))
				remaining -= n
				if readErr != nil {
					return nil, fmt.Errorf("read image build upload: %w", readErr)
				}
				if remaining < 0 {
					return nil, fmt.Errorf("build context exceeds byte limit")
				}
				if !bytes.Equal(old, h.Sum(nil)) {
					return nil, fmt.Errorf("different content collides at %s", guestPath)
				}
				continue
			}
			mode := os.FileMode(hdr.Mode).Perm() //nolint:gosec // tar mode bits are bounded by Perm()
			n, err := writeFileFromTar(dest, tr, mode, remaining)
			if err != nil {
				return nil, err
			}
			remaining -= n
			files = append(files, pkg.File{HostPath: dest, GuestPath: strings.TrimPrefix(guestPath, "/"), Mode: mode})
		default:
			continue
		}
	}
	return files, nil
}

// writeFileFromTar copies the current tar entry to dest, writing at most budget
// bytes. It returns the number of bytes written and an error if the cumulative
// build context would exceed maxBuildContextBytes.
func writeFileFromTar(dest string, tr io.Reader, mode os.FileMode, budget int64) (int64, error) {
	// An exhausted budget still takes an empty file: the copy below catches
	// a single byte over it.
	if budget < 0 {
		return 0, fmt.Errorf("build context exceeds the %d byte limit", maxBuildContextBytes)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", dest, err)
	}
	defer func() { _ = f.Close() }()
	// Copy one byte past the budget so an over-budget file is detected rather
	// than silently truncated.
	n, err := io.Copy(f, io.LimitReader(tr, budget+1))
	if err != nil {
		return n, fmt.Errorf("write %s: %w", dest, err)
	}
	if n > budget {
		return n, fmt.Errorf("build context exceeds the %d byte limit", maxBuildContextBytes)
	}
	return n, nil
}

// safeJoin joins a cleaned, rooted guest path onto base, guaranteeing the
// result stays within base (defends against path traversal in the tar).
func safeJoin(base, guestPath string) (string, error) {
	dest := filepath.Join(base, filepath.FromSlash(guestPath))
	rel, err := filepath.Rel(base, dest)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("build context entry %q escapes context root", guestPath)
	}
	return dest, nil
}

// splitProgram separates the main program file (matched by guest path) from the
// remaining package/source files.
func splitProgram(files []pkg.File, program string) (string, []pkg.File, error) {
	if program == "" {
		return "", nil, fmt.Errorf("build: program path is required")
	}
	want := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+program)), "/")
	var binaryPath string
	pkgFiles := make([]pkg.File, 0, len(files))
	for _, f := range files {
		if f.GuestPath == want {
			binaryPath = f.HostPath
			continue
		}
		pkgFiles = append(pkgFiles, f)
	}
	if binaryPath == "" {
		return "", nil, fmt.Errorf("build: program %q not found in build context", program)
	}
	return binaryPath, pkgFiles, nil
}

// skipLeadingWhitespace discards leading JSON whitespace bytes so the frame
// stream that follows a request starts on its first real byte.
func skipLeadingWhitespace(br *bufio.Reader) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return
		}
		if b != ' ' && b != '\t' && b != '\n' && b != '\r' {
			_ = br.UnreadByte()
			return
		}
	}
}

// drain consumes and discards any remaining frame stream so a connection stays
// in a clean state after an early error.
func drain(stream io.Reader) {
	_, _ = io.Copy(io.Discard, stream)
}

// watchHangup ends the returned context when the client of a streamed
// request hangs up after sending it. stream must be positioned after the
// request's context (extractBuildContext stops at the tar's end): the
// watcher drains the rest of the frame stream, closes drained, and then
// reads conn. The client sends nothing more while it waits for the reply,
// so that read returns only when the client closes the connection, or when
// the handler has replied and handle closes it.
//
// The handler must not read stream again: it waits on drained instead
// before replying, so the client's frame terminator never races the close
// (the reason drain exists).
func watchHangup(ctx context.Context, stream io.Reader, conn net.Conn) (context.Context, context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	drained := make(chan struct{})
	go func() {
		drain(stream)
		close(drained)
		var b [1]byte
		if _, err := conn.Read(b[:]); err != nil {
			cancel()
		}
	}()
	return ctx, cancel, drained
}
