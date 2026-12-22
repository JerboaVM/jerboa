package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/builder"
	pkg "github.com/AitorConS/jerboa/internal/package"
)

// collectCopyFiles resolves every [[copy]] entry under projectRoot into
// pkg.File records ready for buildContextReader. Every source path — and every
// symlink encountered inside a copied file or directory — must stay strictly
// within projectRoot.
func collectCopyFiles(projectRoot string, copies []builder.CopyConfig) ([]pkg.File, error) {
	if len(copies) == 0 {
		return nil, nil
	}
	realRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("copy: resolve project root: %w", err)
	}
	var out []pkg.File
	for i, c := range copies {
		files, err := collectOneCopy(projectRoot, realRoot, c)
		if err != nil {
			return nil, fmt.Errorf("copy[%d] (%s -> %s): %w", i, c.Src, c.Dst, err)
		}
		out = append(out, files...)
	}
	return out, nil
}

func collectOneCopy(projectRoot, realRoot string, c builder.CopyConfig) ([]pkg.File, error) {
	if strings.TrimSpace(c.Src) == "" || strings.TrimSpace(c.Dst) == "" {
		return nil, fmt.Errorf("src and dst are required")
	}
	if filepath.IsAbs(c.Src) || strings.HasPrefix(c.Src, "/") || strings.HasPrefix(c.Src, `\`) {
		return nil, fmt.Errorf("src %q must be relative to the project root", c.Src)
	}
	for _, part := range strings.Split(strings.ReplaceAll(c.Src, `\`, "/"), "/") {
		if part == ".." {
			return nil, fmt.Errorf("src %q must not escape the project root", c.Src)
		}
	}
	dstSlash := filepath.ToSlash(c.Dst)
	if !strings.HasPrefix(dstSlash, "/") {
		return nil, fmt.Errorf("dst %q must be an absolute path inside the image", c.Dst)
	}
	for _, part := range strings.Split(dstSlash, "/") {
		if part == ".." {
			return nil, fmt.Errorf("dst %q must not contain parent traversal", c.Dst)
		}
	}
	cleanDst := path.Clean(dstSlash)

	srcHost := filepath.Join(projectRoot, filepath.FromSlash(c.Src))
	linfo, err := os.Lstat(srcHost)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", c.Src, err)
	}
	resolved, err := resolveContainedPath(realRoot, srcHost)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", c.Src, err)
	}
	if info.Mode().IsRegular() {
		if cleanDst == "/" {
			return nil, fmt.Errorf("cannot copy file to /; specify a destination file path")
		}
		linkRoot := ""
		if linfo.Mode()&os.ModeSymlink != 0 {
			linkRoot = realRoot
		}
		return []pkg.File{{
			HostPath:    srcHost,
			GuestPath:   strings.TrimPrefix(cleanDst, "/"),
			FromContext: true,
			Walked:      info,
			LinkRoot:    linkRoot,
		}}, nil
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is neither a regular file nor a directory", c.Src)
	}

	var out []pkg.File
	dstPrefix := strings.TrimPrefix(cleanDst, "/")
	walkErr := filepath.WalkDir(resolved, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(resolved, p)
		if err != nil {
			return fmt.Errorf("relative path for %s: %w", p, err)
		}
		if rel == "." {
			if dstPrefix != "" {
				out = append(out, pkg.File{GuestPath: dstPrefix, IsDir: true, FromContext: true})
			}
			return nil
		}
		guest := filepath.ToSlash(rel)
		if dstPrefix != "" {
			guest = dstPrefix + "/" + guest
		}
		entryLinfo, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", rel, err)
		}
		if entryLinfo.Mode()&os.ModeSymlink != 0 {
			targetResolved, err := resolveContainedPath(realRoot, p)
			if err != nil {
				return err
			}
			targetInfo, err := os.Stat(targetResolved)
			if err != nil {
				return fmt.Errorf("stat symlink target %s: %w", rel, err)
			}
			if targetInfo.IsDir() {
				return fmt.Errorf("symlink directory %s inside [[copy]] is not supported", rel)
			}
			if !targetInfo.Mode().IsRegular() {
				return fmt.Errorf("symlink %s does not point to a regular file", rel)
			}
			out = append(out, pkg.File{
				HostPath:    p,
				GuestPath:   guest,
				FromContext: true,
				Walked:      targetInfo,
				LinkRoot:    realRoot,
			})
			return nil
		}
		if d.IsDir() {
			out = append(out, pkg.File{GuestPath: guest, IsDir: true, FromContext: true})
			return nil
		}
		if !entryLinfo.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type at %s", rel)
		}
		out = append(out, pkg.File{
			HostPath:    p,
			GuestPath:   guest,
			FromContext: true,
			Walked:      entryLinfo,
		})
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("walk %s: %w", c.Src, walkErr)
	}
	return out, nil
}

// resolveContainedPath ensures p (after resolving all symlinks) lies strictly
// within realRoot (or equals realRoot).
func resolveContainedPath(realRoot, p string) (string, error) {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", p, err)
	}
	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q resolves outside the project root", p)
	}
	return resolved, nil
}

// resolveBaseImage locates fromRef in the daemon's local store for platform,
// or pulls and verifies it from the registry (using the same signature checks
// as `jerboa pull`) when it is not present locally. When verify is true or
// identity is non-empty, fromRef is always resolved and verified against the
// remote registry so an unverified local tag cannot bypass signature checks.
func resolveBaseImage(cmd *cobra.Command, endpoint, fromRef, platform string, verify bool, identity string) (api.ImageManifestResult, error) {
	client, err := api.Dial(endpoint)
	if err != nil {
		return api.ImageManifestResult{}, fmt.Errorf("connect to daemon: %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := requireBaseImage(cmd.Context(), client); err != nil {
		return api.ImageManifestResult{}, err
	}

	if !verify && identity == "" {
		got, err := client.ImageGetWithKernel(cmd.Context(), fromRef)
		if err == nil && (platform == "" || got.Platform == "" || got.Platform == platform) {
			return got, nil
		}
		if !strings.Contains(fromRef, "/") {
			if err == nil {
				return api.ImageManifestResult{}, fmt.Errorf("base image %q is %s, not %s", fromRef, got.Platform, platform)
			}
			return api.ImageManifestResult{}, fmt.Errorf("base image %q not found locally: %w", fromRef, err)
		}
	} else if !strings.Contains(fromRef, "/") {
		return api.ImageManifestResult{}, fmt.Errorf("base image %q cannot be verified with --verify/--identity because it is a local name, not a remote registry reference", fromRef)
	}

	// Pull and verify from the registry using the same flow as `jerboa pull`.
	pulled, pullErr := pullImage(cmd, endpoint, fromRef, pullOptions{
		platform: platform,
		verify:   verify,
		identity: identity,
	})
	if pullErr != nil {
		return api.ImageManifestResult{}, fmt.Errorf("pull base image %s: %w", fromRef, pullErr)
	}
	got, err := client.ImageGetWithKernel(cmd.Context(), pulled.Image.DiskDigest)
	if err != nil {
		return api.ImageManifestResult{}, fmt.Errorf("inspect pulled base image %s: %w", fromRef, err)
	}
	return got, nil
}

func requireBaseImage(ctx context.Context, client *api.Client) error {
	info, err := client.DaemonInfo(ctx)
	if err != nil {
		return fmt.Errorf("ask daemon whether it supports base images (from): %w", err)
	}
	if !info.BaseImage {
		return fmt.Errorf("the daemon (jerboad %s) does not support base images (from): restart it from this release of Jerboa (jerboa daemon restart)", info.Version)
	}
	return nil
}
