package attest

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/imageindex"
)

// Store is where a client keeps what a pull's signature check reads and
// writes: the policy, the remembered signers and the Sigstore cache. The CLI
// and the daemon run the same check from the same Store (~/.jerboa), so an
// image reaches the image store only after it, whichever client asked.
type Store struct {
	Policy        string
	Signers       string
	SigstoreCache string
	// Trust returns the trusted root signatures are verified against; nil
	// means LoadTrust through SigstoreCache.
	Trust func(ctx context.Context) (root.TrustedMaterial, error)
	// Checks are what a signature must carry; nil means what public-good
	// Sigstore gives every signature. Set together with Trust, for a
	// private Sigstore instance.
	Checks *Checks
}

// StoreIn is the Store of the files in dir.
func StoreIn(dir string) Store {
	return Store{
		Policy:        filepath.Join(dir, "policy.json"),
		Signers:       filepath.Join(dir, "signers.json"),
		SigstoreCache: filepath.Join(dir, "sigstore"),
	}
}

// Verification is how a pull or verify checks an image's signatures.
type Verification struct {
	// ID is who must have signed; nil means the workflow the registry
	// recorded for each attestation.
	ID *Identity
	// Source says where ID comes from, for messages.
	Source string
	// Required fails an image without signatures.
	Required bool
	// Remember records the signer once it verifies.
	Remember bool
}

// SourceIdentity, SourcePolicy and SourceRemembered are the Sources of a
// Verification whose ID was given, came from the policy, or was remembered.
const (
	SourceIdentity   = "--identity"
	SourcePolicy     = "the policy"
	SourceRemembered = "remembered"
)

// VerificationFor returns how ref is checked: against identity, the policy's
// rule for its namespace (official images always have one), or the signer
// remembered for its repository, all required; otherwise against the
// registry's record, required only with verify, and remembered.
func (st Store) VerificationFor(ref naming.ImageReference, identity string, verify bool) (Verification, error) {
	if identity != "" {
		id, err := ParseIdentity(identity)
		if err != nil {
			return Verification{}, err
		}
		return Verification{ID: &id, Source: SourceIdentity, Required: true}, nil
	}
	policy, err := LoadPolicy(st.Policy)
	if err != nil {
		return Verification{}, err
	}
	id, ok, err := policy.For(ref.Registry, ref.Namespace)
	if err != nil {
		return Verification{}, err
	}
	if ok {
		return Verification{ID: &id, Source: SourcePolicy, Required: true}, nil
	}
	signers, err := LoadSigners(st.Signers)
	if err != nil {
		return Verification{}, err
	}
	if id, ok := signers.Get(ref); ok {
		return Verification{ID: &id, Source: SourceRemembered, Required: true}, nil
	}
	return Verification{Required: verify, Remember: true}, nil
}

// PullVerifications returns the checks a pull (at the CLI and in the
// daemon) or a verify must all pass. The policy's rule and the remembered
// signer always apply: neither a flag nor a request can loosen them. The caller's
// identity only adds a requirement: with a rule it is checked as well (so a
// different signer fails one of the two), and without one it is the check,
// required and not remembered, as jerboa pull --identity. verify can only
// make an unsigned image fail.
func (st Store) PullVerifications(ref naming.ImageReference, identity string, verify bool) ([]Verification, error) {
	base, err := st.VerificationFor(ref, "", verify)
	if err != nil {
		return nil, err
	}
	if identity == "" {
		return []Verification{base}, nil
	}
	id, err := ParseIdentity(identity)
	if err != nil {
		return nil, err
	}
	caller := Verification{ID: &id, Source: SourceIdentity, Required: true}
	if base.ID == nil {
		return []Verification{caller}, nil
	}
	return []Verification{base, caller}, nil
}

// VerifySubject checks the signatures of subject, a recipe or index of the
// repository ref names, as v says. It returns nil results for an unsigned
// image v does not require signed. When v remembers and the check verifies,
// the signer is recorded and returned as remembered, without its ref.
func (st Store) VerifySubject(ctx context.Context, ref naming.ImageReference, subject string, v Verification) (results []Result, remembered *Identity, err error) {
	cl := client.New(ref.Registry)
	d, err := cl.Discover(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !d.Supports(client.FeatureAttestations) {
		if v.Required {
			return nil, nil, fmt.Errorf("%s does not store attestations, so %s cannot be verified", ref.Registry, ref)
		}
		return nil, nil, nil
	}
	repo := SubjectName(ref)
	// Unsigned and not required: nothing to verify, so no trusted root needed.
	if !v.Required {
		list, err := cl.Attestations(ctx, d.CDN, ref.Namespace, ref.Repository, subject)
		if err != nil {
			return nil, nil, err
		}
		if len(list) == 0 {
			return nil, nil, nil
		}
	}
	trusted, err := st.trust(ctx)
	if err != nil {
		return nil, nil, err
	}
	results, err = st.Checks.orPublicGood().check(ctx, cl, d.CDN, ref, subject, v.ID, trusted)
	switch {
	case err == nil:
	case v.Source == SourceRemembered:
		return nil, nil, fmt.Errorf("%s was signed by %s before, and %s is not: %w\nIf its publisher changed on purpose, run: jerboa registry signers forget %s", repo, v.ID, ref, err, repo)
	case v.ID != nil:
		return nil, nil, fmt.Errorf("%s is not signed by %s (%s): %w", ref, v.ID, v.Source, err)
	default:
		return nil, nil, fmt.Errorf("%s fails its signature check: %w", ref, err)
	}
	if v.Remember {
		signer := results[len(results)-1].Identity
		signers, err := LoadSigners(st.Signers)
		if err != nil {
			return nil, nil, err
		}
		if err := signers.Remember(ref, signer); err != nil {
			return nil, nil, err
		}
		signer.Ref = ""
		remembered = &signer
	}
	return results, remembered, nil
}

func (st Store) trust(ctx context.Context) (root.TrustedMaterial, error) {
	if st.Trust != nil {
		return st.Trust(ctx)
	}
	t, err := LoadTrust(ctx, st.SigstoreCache)
	if err != nil {
		return nil, err
	}
	return t.Root, nil
}

// ResolveSubject returns the recipe ref names: its digest, or what its tag
// names, choosing the platform's recipe from an index (the host's when
// platform is empty).
func ResolveSubject(ctx context.Context, ref naming.ImageReference, platform string) (string, error) {
	if ref.Digest != "" {
		return ref.Digest, nil
	}
	cl := client.New(ref.Registry)
	d, err := cl.Discover(ctx)
	if err != nil {
		return "", err
	}
	tag, err := cl.Tag(ctx, d.CDN, ref.Namespace, ref.Repository, ref.Tag)
	if err != nil {
		return "", err
	}
	if tag.Index == "" {
		return tag.Recipe, nil
	}
	data, err := cl.Index(ctx, d.CDN, tag.Index)
	if err != nil {
		return "", err
	}
	ix, err := imageindex.Parse(data)
	if err != nil {
		return "", err
	}
	recipe, _, err := ix.Choose(platform)
	return recipe, err
}

// VerifyStored checks the Sigstore signatures of an image already in the
// image store, pulled from the repository ref names as the recipe subject:
// against the same checks a pull with --verify makes (the policy's rule, the
// remembered signer, else the registry's record of the publisher), with an
// unsigned image failing. It remembers nothing: only pulls do.
func (st Store) VerifyStored(ctx context.Context, ref naming.ImageReference, subject string) ([]Result, error) {
	checks, err := st.PullVerifications(ref, "", true)
	if err != nil {
		return nil, err
	}
	var first []Result
	for _, v := range checks {
		v.Required, v.Remember = true, false
		results, _, err := st.VerifySubject(ctx, ref, subject, v)
		if err != nil {
			return nil, err
		}
		if first == nil {
			first = results
		}
	}
	return first, nil
}
