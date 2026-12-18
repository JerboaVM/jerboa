package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/naming"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/registry/attest"
	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/transfer"
)

// EnableRegistry turns on Image.Push and Image.Pull. They need the image
// store and the recipe store (EnableRecipes) as well. signing is where the
// policy and the remembered signers are kept: Image.Pull checks every
// image's signatures against them before it stores anything, as the CLI
// does, so no client can put an image in the store without that check.
func (s *Server) EnableRegistry(signing attest.Store) {
	s.registry = true
	s.signing = signing
}

// DisableRegistry records why Image.Push and Image.Pull stay off, so the
// client that asks for one is told the reason, not only the daemon's log.
func (s *Server) DisableRegistry(reason string) {
	s.registry = false
	s.registryOff = reason
}

func (s *Server) registryEnabled() *api.RPCError {
	if s.imgStore == nil || s.recipes == nil || !s.registry {
		msg := "registry push and pull are disabled on this daemon"
		if s.registryOff != "" {
			msg += ": " + s.registryOff
		}
		return &api.RPCError{Code: -32601, Message: msg}
	}
	return nil
}

func rpcErr(err error) *api.RPCError { return &api.RPCError{Code: -32000, Message: err.Error()} }

// countTransfer counts a push or a pull the daemon attempted and, when
// failed, its failure, for jerboa_push_total, jerboa_pull_total and their
// _errors_total.
func (s *Server) countTransfer(push, failed bool) {
	if s.collectors == nil {
		return
	}
	total, errs := s.collectors.PullTotal, s.collectors.PullErrorsTotal
	if push {
		total, errs = s.collectors.PushTotal, s.collectors.PushErrorsTotal
	}
	total.Inc()
	if failed {
		errs.Inc()
	}
}

func (s *Server) handleImageTag(params json.RawMessage) (any, *api.RPCError) {
	if s.imgStore == nil {
		return nil, &api.RPCError{Code: -32601, Message: "method not found: Image.Tag (image store disabled)"}
	}
	var p api.ImageTagParams
	if err := json.Unmarshal(params, &p); err != nil || p.Source == "" || p.Name == "" || p.Tag == "" {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: source, name and tag are required"}
	}
	if err := naming.ValidateLocalImageName(p.Name, p.Tag); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: err.Error()}
	}
	m, err := s.imgStore.Tag(p.Source, p.Name, p.Tag)
	if err != nil {
		return nil, rpcErr(err)
	}
	return s.imageManifestResult(m), nil
}

func (s *Server) handleImagePush(ctx context.Context, params json.RawMessage) (_ any, rerr *api.RPCError) {
	if e := s.registryEnabled(); e != nil {
		return nil, e
	}
	defer func() { s.countTransfer(true, rerr != nil) }()
	var p api.ImagePushParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	ref, err := naming.ParseImageReference(p.Reference)
	if err != nil {
		return nil, rpcErr(err)
	}
	if ref.Digest != "" {
		return nil, rpcErr(fmt.Errorf("push needs a tag, not a digest"))
	}
	local := ref.Name() + ":" + ref.Tag
	m, _, err := s.imgStore.Resolve(local)
	if err != nil {
		return nil, rpcErr(fmt.Errorf("%s is not in the image store; jerboa tag an image with this name first", local))
	}
	if m.Recipe == "" {
		return nil, rpcErr(fmt.Errorf("%s has no recipe; rebuild it with this daemon", local))
	}
	res, err := transfer.Push(ctx, transfer.PushOptions{
		Client: client.New(ref.Registry), Token: p.Token, Ref: ref,
		Store: s.recipes, Recipe: m.Recipe,
	})
	if err != nil {
		return nil, rpcErr(err)
	}
	return api.ImagePushResult{
		Reference: ref.String(), Recipe: res.Recipe, Blobs: res.Blobs,
		BlobsUploaded: res.BlobsUploaded, PacksUploaded: res.PacksUploaded, BytesUploaded: res.BytesUploaded,
	}, nil
}

func (s *Server) handleImagePull(ctx context.Context, params json.RawMessage) (_ any, rerr *api.RPCError) {
	if e := s.registryEnabled(); e != nil {
		return nil, e
	}
	defer func() { s.countTransfer(false, rerr != nil) }()
	var p api.ImagePullParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &api.RPCError{Code: -32602, Message: "invalid params: " + err.Error()}
	}
	ref, err := naming.ParseImageReference(p.Reference)
	if err != nil {
		return nil, rpcErr(err)
	}
	if p.Platform != "" {
		if err := pkg.ValidatePlatform(p.Platform); err != nil {
			return nil, rpcErr(err)
		}
	}
	limits, err := transfer.LimitsFromEnv(os.Getenv)
	if err != nil {
		return nil, rpcErr(fmt.Errorf("pull: the daemon's environment: %w", err))
	}
	// The recipe is checked before anything is fetched, and the recipe that
	// verified is the one pulled, not what the tag names a moment later.
	subject := p.Recipe
	if subject == "" {
		if subject, err = attest.ResolveSubject(ctx, ref, p.Platform); err != nil {
			return nil, rpcErr(err)
		}
	}
	// The caller's identity and verify can only add to the policy and the
	// remembered signer, never replace them.
	checks, err := s.signing.PullVerifications(ref, p.Identity, p.Verify)
	if err != nil {
		return nil, &api.RPCError{Code: api.CodeSignatureRefused, Message: err.Error()}
	}
	var sbom []byte
	for _, v := range checks {
		results, remembered, err := s.signing.VerifySubject(ctx, ref, subject, v)
		if err != nil {
			// Its own code, so a client says the check failed, not the
			// download it never started.
			return nil, &api.RPCError{Code: api.CodeSignatureRefused, Message: fmt.Errorf("%w; nothing was pulled", err).Error()}
		}
		if sbom == nil {
			sbom = verifiedSBOM(results)
		}
		if remembered != nil {
			// Later pulls of the repository, from any client, require this signer.
			slog.Info("image pull: remembering the signer of a repository", "repository", attest.SubjectName(ref), "signer", remembered.String())
		}
	}
	out, err := s.imgStore.TempFile(".pull-*.img")
	if err != nil {
		return nil, rpcErr(err)
	}
	defer func() { _ = os.Remove(out) }()
	res, err := transfer.Pull(ctx, transfer.PullOptions{
		Client: client.New(ref.Registry), Ref: ref, Store: s.recipes, Out: out,
		NoCount: p.NoCount || transfer.DoNotTrack(), Platform: p.Platform, Recipe: subject,
		Have: s.imgStore.Has, Limits: limits,
	})
	if err != nil {
		return nil, rpcErr(err)
	}
	r := res.Parsed
	tag := ref.Tag
	if tag == "" {
		tag = strings.TrimPrefix(res.Recipe, "sha256:")[:12]
	}
	manifest := image.Manifest{
		SchemaVersion: image.SchemaKernel,
		Kernel:        image.KernelJerboa,
		Platform:      r.Platform,
		Architecture:  r.Architecture,
		Packages:      r.Packages,
		Config:        r.Config,
		Layout:        r.Layout,
		Created:       time.Now().UTC(),
		DiskSize:      r.DiskSize,
		Recipe:        res.Recipe,
	}
	var m image.Manifest
	if res.AlreadyCached {
		// The store holds the recipe's disk: only the tag is written.
		manifest.DiskDigest = r.DiskDigest
		var ok bool
		if m, ok, err = s.imgStore.PutStored(ref.Name(), tag, manifest); err == nil && !ok {
			err = fmt.Errorf("the image was removed during the pull: pull %s again", ref)
		}
	} else {
		m, err = s.imgStore.PutMove(ref.Name(), tag, manifest, out)
	}
	if err != nil {
		return nil, rpcErr(err)
	}
	if m.DiskDigest != r.DiskDigest {
		return nil, rpcErr(fmt.Errorf("stored disk %s differs from the recipe's %s", m.DiskDigest, r.DiskDigest))
	}
	s.keepPulledSBOM(m, sbom)
	return api.ImagePullResult{
		Image: s.imageManifestResult(m), Recipe: res.Recipe, Index: res.Index, Blobs: res.Blobs,
		BlobsFetched: res.BlobsFetched, Requests: res.Requests, BytesFetched: res.BytesFetched,
	}, nil
}

// verifiedSBOM is the CycloneDX document of the SBOM attestation among the
// verified results of a pull's signature check, or nil when there is none
// (an unsigned image, or one signed without an SBOM).
func verifiedSBOM(results []attest.Result) []byte {
	for _, r := range results {
		if r.PredicateType != attest.SBOMType {
			continue
		}
		var st attest.Statement
		if err := json.Unmarshal(r.Statement, &st); err != nil || !json.Valid(st.Predicate) {
			continue
		}
		return st.Predicate
	}
	return nil
}

// keepPulledSBOM stores with the pulled disk the SBOM its publisher signed,
// so jerboa images sbom shows it as it shows a built image's. The signature
// covers the recipe the pull fetched, and the recipe names the disk. A disk
// that already has an SBOM (built here) keeps its own. A failure leaves the
// image without one, which is not a reason to undo the pull.
func (s *Server) keepPulledSBOM(m image.Manifest, sbom []byte) {
	if sbom == nil {
		return
	}
	if _, err := s.imgStore.SBOM(m.DiskDigest); !errors.Is(err, image.ErrNoSBOM) {
		return
	}
	if err := s.imgStore.SetSBOM(m.DiskDigest, sbom); err != nil {
		slog.Warn("image pull: could not store the signed SBOM", "image", m.Name+":"+m.Tag, "err", err)
	}
}
