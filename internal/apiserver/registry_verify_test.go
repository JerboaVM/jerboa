//go:build linux || (darwin && arm64)

package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/diskclone"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/registry/attest"
	"github.com/AitorConS/jerboa/internal/registry/attest/attesttest"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/recipe"
	"github.com/AitorConS/jerboa/internal/registry/registrytest"
	"github.com/AitorConS/jerboa/internal/registry/transfer"
)

// pushUnsignedImage records a small disk image and pushes it to reg as
// alice/web:v1, without attestations, and returns its reference and recipe.
func pushUnsignedImage(t *testing.T, reg *registrytest.Server) (naming.ImageReference, string) {
	t.Helper()
	return pushImage(t, reg, "v1", 7)
}

// pushImage records a small disk image whose bytes depend on seed and
// pushes it to reg as alice/web:tag, without attestations.
func pushImage(t *testing.T, reg *registrytest.Server, tag string, seed int) (naming.ImageReference, string) {
	t.Helper()
	return pushImageTo(t, reg, "web", tag, seed)
}

// pushImageTo is pushImage to alice/repo.
func pushImageTo(t *testing.T, reg *registrytest.Server, repo, tag string, seed int) (naming.ImageReference, string) {
	t.Helper()
	ctx := context.Background()
	local, err := cas.New(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	data := make([]byte, 2*recipe.ChunkSize)
	for i := range data {
		data[i] = byte(i*seed) | 1
	}
	disk := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(disk, data, 0o600))
	digest, err := diskclone.HashFile(disk)
	require.NoError(t, err)
	rec, err := recipe.Recorder{Store: local}.Record(ctx, image.BuildRecord{
		Manifest: image.Manifest{
			SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa,
			Platform: "linux/amd64", Architecture: "amd64", Config: image.Config{Memory: "256M", CPUs: 1},
			DiskDigest: digest, DiskSize: int64(len(data)),
		},
		DiskPath: disk,
	})
	require.NoError(t, err)
	ref, err := naming.ParseImageReference(reg.Host() + "/alice/" + repo + ":" + tag)
	require.NoError(t, err)
	_, err = transfer.Push(ctx, transfer.PushOptions{Client: client.New(ref.Registry), Token: "t", Ref: ref, Store: local, Recipe: rec})
	require.NoError(t, err)
	return ref, rec
}

// Image.Pull checks signatures itself, as jerboa pull does, so a client that
// calls it directly cannot store an image that the policy, a remembered
// signer or --verify requires signed. Nothing is stored or fetched then.
func TestImagePullChecksSignaturesInTheDaemon(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ref, rec := pushUnsignedImage(t, reg)

	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	newEnv := func(t *testing.T) (*faultEnv, attest.Store, string) {
		e := newFaultEnv(t)
		blobs, err := cas.New(t.TempDir())
		require.NoError(t, err)
		home := t.TempDir()
		store := attest.StoreIn(home)
		useTestSigstore(&store, vs)
		e.s.recipes = blobs
		e.s.EnableRegistry(store)
		return e, store, home
	}
	requireRefused := func(t *testing.T, e *faultEnv, p api.ImagePullParams, want string) {
		t.Helper()
		_, rpcErr := e.call("Image.Pull", p)
		require.NotNil(t, rpcErr, "an image the check requires signed was pulled")
		require.Contains(t, rpcErr.Message, want)
		require.Contains(t, rpcErr.Message, "nothing was pulled")
		require.Equal(t, api.CodeSignatureRefused, rpcErr.Code, "a refusal by the signature check has its own code")
		_, _, err := e.imgs.Resolve(ref.Name() + ":v1")
		require.Error(t, err, "the refused image is in the store")
		require.False(t, e.s.recipes.Has(rec), "the refused image's recipe was fetched")
	}
	pull := api.ImagePullParams{Reference: ref.String(), NoCount: true}

	t.Run("a policy rule", func(t *testing.T) {
		e, _, home := newEnv(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, "policy.json"),
			[]byte(`{"require":[{"registry":"`+reg.Host()+`","namespace":"alice","identity":"alice/images"}]}`), 0o600))
		requireRefused(t, e, pull, "is not signed by alice/images (the policy)")
	})
	t.Run("a remembered signer", func(t *testing.T) {
		e, store, _ := newEnv(t)
		signers, err := attest.LoadSigners(store.Signers)
		require.NoError(t, err)
		id, err := attest.ParseIdentity("alice/images/.github/workflows/publish.yml")
		require.NoError(t, err)
		require.NoError(t, signers.Remember(ref, id))
		requireRefused(t, e, pull, "was signed by alice/images/.github/workflows/publish.yml before")
	})
	t.Run("an identity the caller names", func(t *testing.T) {
		e, _, _ := newEnv(t)
		p := pull
		p.Identity = "alice/images"
		requireRefused(t, e, p, "is not signed by alice/images (--identity)")
	})
	t.Run("verify", func(t *testing.T) {
		e, _, _ := newEnv(t)
		p := pull
		p.Verify = true
		requireRefused(t, e, p, "fails its signature check")
	})
	t.Run("the recipe the caller checked is checked again", func(t *testing.T) {
		e, _, home := newEnv(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, "policy.json"),
			[]byte(`{"require":[{"registry":"`+reg.Host()+`","namespace":"alice","identity":"alice/images"}]}`), 0o600))
		p := pull
		p.Recipe = rec
		requireRefused(t, e, p, "is not signed by alice/images")
	})
	t.Run("nothing requires it signed", func(t *testing.T) {
		e, _, _ := newEnv(t)
		_, rpcErr := e.call("Image.Pull", pull)
		require.Nil(t, rpcErr)
		m, _, err := e.imgs.Resolve(ref.Name() + ":v1")
		require.NoError(t, err)
		require.Equal(t, rec, m.Recipe)
	})
}

// useTestSigstore makes store verify against vs, sigstore-go's test
// instance, asking only for what that instance gives a signature: a
// transparency log entry and an observer timestamp (no certificate
// transparency entry, no source repository claim).
func useTestSigstore(store *attest.Store, vs *ca.VirtualSigstore) {
	store.Trust = func(context.Context) (root.TrustedMaterial, error) { return vs, nil }
	store.Checks = &attest.Checks{VerifierOptions: []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1)}}
}

// publisherWorkflow is the workflow registrytest records as the uploader of
// attestations (registrytest.DefaultPublisher), as Fulcio names it.
const publisherWorkflow = "https://github.com/" + registrytest.DefaultPublisher + "@refs/heads/main"

type signerFunc func(context.Context, []byte) ([]byte, error)

func (f signerFunc) Sign(ctx context.Context, statement []byte) ([]byte, error) {
	return f(ctx, statement)
}

// signImage uploads an SBOM attestation of recipe, signed by vs as the
// registry's recorded publisher.
func signImage(t *testing.T, vs *ca.VirtualSigstore, ref naming.ImageReference, recipe string) {
	t.Helper()
	signImageAs(t, vs, ref, recipe, publisherWorkflow)
}

// signImageAs uploads an SBOM attestation of recipe signed by vs as
// workflow, which must be the workflow the registry records as publisher.
func signImageAs(t *testing.T, vs *ca.VirtualSigstore, ref naming.ImageReference, recipe, workflow string) {
	t.Helper()
	signer := signerFunc(func(_ context.Context, statement []byte) ([]byte, error) {
		return attesttest.SignedBundle(t, vs, workflow, attest.GitHubIssuer, statement, time.Now()), nil
	})
	_, err := attest.Publish(context.Background(), client.New(ref.Registry), "t", ref, recipe,
		[]attest.Predicate{{Type: attest.SBOMType, Body: []byte(`{"bomFormat":"CycloneDX"}`)}}, signer)
	require.NoError(t, err)
}

// A signed image pulled through Image.Pull is verified for real: the daemon
// remembers its signer, says so in its log, and refuses a later unsigned
// image of the repository; a policy rule is enforced against the signature.
func TestImagePullVerifiesAndRemembersSigners(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	reg := registrytest.New()
	defer reg.Close()
	ref, rec := pushImage(t, reg, "v1", 7)
	signImage(t, vs, ref, rec)
	unsigned, unsignedRec := pushImage(t, reg, "v2", 11)

	e := newFaultEnv(t)
	blobs, err := cas.New(t.TempDir())
	require.NoError(t, err)
	home := t.TempDir()
	store := attest.StoreIn(home)
	useTestSigstore(&store, vs)
	e.s.recipes = blobs
	e.s.EnableRegistry(store)

	var logs bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })

	_, rpcErr := e.call("Image.Pull", api.ImagePullParams{Reference: ref.String(), NoCount: true})
	require.Nil(t, rpcErr)
	m, _, err := e.imgs.Resolve(ref.Name() + ":v1")
	require.NoError(t, err)
	require.Equal(t, rec, m.Recipe)
	signers, err := attest.LoadSigners(store.Signers)
	require.NoError(t, err)
	got, ok := signers.Get(ref)
	require.True(t, ok, "the signer was not remembered")
	require.Equal(t, registrytest.DefaultPublisher, got.String())
	require.Contains(t, logs.String(), "remembering the signer")
	require.Contains(t, logs.String(), attest.SubjectName(ref))
	require.Contains(t, logs.String(), registrytest.DefaultPublisher)

	// A later unsigned image of the repository is refused.
	_, rpcErr = e.call("Image.Pull", api.ImagePullParams{Reference: unsigned.String(), NoCount: true})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "was signed by "+registrytest.DefaultPublisher+" before")
	_, _, err = e.imgs.Resolve(unsigned.Name() + ":v2")
	require.Error(t, err)
	require.False(t, blobs.Has(unsignedRec))

	// The signed image passes a rule that names its signer, and fails one
	// that names another.
	policy := filepath.Join(home, "policy.json")
	require.NoError(t, os.WriteFile(policy,
		[]byte(`{"require":[{"registry":"`+reg.Host()+`","namespace":"alice","identity":"acme/images/.github/workflows/publish.yml@refs/heads/main"}]}`), 0o600))
	require.NoError(t, e.imgs.Remove(ref.Name()+":v1"))
	_, rpcErr = e.call("Image.Pull", api.ImagePullParams{Reference: ref.String(), NoCount: true})
	require.Nil(t, rpcErr)
	require.NoError(t, os.WriteFile(policy,
		[]byte(`{"require":[{"registry":"`+reg.Host()+`","namespace":"alice","identity":"alice/images"}]}`), 0o600))
	_, rpcErr = e.call("Image.Pull", api.ImagePullParams{Reference: ref.String(), NoCount: true})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "is not signed by alice/images (the policy)")
}

// The identity and verify a caller sends can only add to the policy's rule
// and the remembered signer: with a rule, the image must satisfy both; a
// caller's identity is the requirement only where no rule applies, and is
// not remembered.
func TestImagePullCallerIdentityOnlyAddsRequirements(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	reg := registrytest.New()
	defer reg.Close()
	ref, rec := pushImage(t, reg, "v1", 7)
	signImage(t, vs, ref, rec)
	unsigned, _ := pushImage(t, reg, "v2", 11)
	const signer = registrytest.DefaultPublisher + "@refs/heads/main"

	newEnv := func(t *testing.T, policy string, remembered string) (*faultEnv, attest.Store) {
		t.Helper()
		e := newFaultEnv(t)
		blobs, err := cas.New(t.TempDir())
		require.NoError(t, err)
		home := t.TempDir()
		store := attest.StoreIn(home)
		useTestSigstore(&store, vs)
		e.s.recipes = blobs
		e.s.EnableRegistry(store)
		if policy != "" {
			require.NoError(t, os.WriteFile(store.Policy,
				[]byte(`{"require":[{"registry":"`+reg.Host()+`","namespace":"alice","identity":"`+policy+`"}]}`), 0o600))
		}
		if remembered != "" {
			signers, err := attest.LoadSigners(store.Signers)
			require.NoError(t, err)
			id, err := attest.ParseIdentity(remembered)
			require.NoError(t, err)
			require.NoError(t, signers.Remember(ref, id))
		}
		return e, store
	}
	pull := func(e *faultEnv, r naming.ImageReference, identity string, verify bool) *api.RPCError {
		_, rpcErr := e.call("Image.Pull", api.ImagePullParams{Reference: r.String(), NoCount: true, Identity: identity, Verify: verify})
		return rpcErr
	}

	cases := []struct {
		name, policy, remembered, identity string
		ref                                naming.ImageReference
		refused                            string // empty: pulled
	}{
		{name: "the caller's identity does not replace the policy's", policy: "alice/images", identity: signer, ref: ref,
			refused: "is not signed by alice/images (the policy)"},
		{name: "the caller's identity does not replace the remembered signer", remembered: "alice/images/.github/workflows/publish.yml", identity: signer, ref: ref,
			refused: "was signed by alice/images/.github/workflows/publish.yml before"},
		{name: "a narrower identity than the policy's adds to it", policy: "acme/images", identity: signer, ref: ref},
		{name: "another identity than the policy's fails", policy: "acme/images", identity: "alice/images", ref: ref,
			refused: "is not signed by alice/images (--identity)"},
		{name: "without a rule the caller's identity is required", identity: "alice/images", ref: ref,
			refused: "is not signed by alice/images (--identity)"},
		{name: "without a rule the caller's identity can pass", identity: signer, ref: ref},
		{name: "the policy applies without verify", policy: "acme/images", ref: unsigned,
			refused: "is not signed by acme/images (the policy)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, store := newEnv(t, c.policy, c.remembered)
			rpcErr := pull(e, c.ref, c.identity, false)
			_, _, err := e.imgs.Resolve(c.ref.Name() + ":" + c.ref.Tag)
			if c.refused != "" {
				require.NotNil(t, rpcErr)
				require.Contains(t, rpcErr.Message, c.refused)
				require.Error(t, err, "the refused image is in the store")
				return
			}
			require.Nil(t, rpcErr)
			require.NoError(t, err)
			if c.remembered == "" && c.policy == "" {
				signers, err := attest.LoadSigners(store.Signers)
				require.NoError(t, err)
				require.Empty(t, signers.List(), "a caller's identity is not remembered")
			}
		})
	}
}

// Two first pulls of one repository through daemons that share the signing
// directory, signed by different workflows, run at once: one is pulled and
// its signer remembered, the other is refused, and the remembered signer is
// the one whose image was pulled.
func TestImagePullConcurrentFirstPullsKeepOneSigner(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	reg := registrytest.New()
	defer reg.Close()
	first, firstRec := pushImage(t, reg, "v1", 7)
	signImage(t, vs, first, firstRec)
	const other = "other/images/.github/workflows/publish.yml"
	reg.Publisher = other
	second, secondRec := pushImage(t, reg, "v2", 11)
	signImageAs(t, vs, second, secondRec, "https://github.com/"+other+"@refs/heads/main")

	home := t.TempDir()
	store := attest.StoreIn(home)
	useTestSigstore(&store, vs)
	envs := make([]*faultEnv, 2)
	for i := range envs {
		e := newFaultEnv(t)
		blobs, err := cas.New(t.TempDir())
		require.NoError(t, err)
		e.s.recipes = blobs
		e.s.EnableRegistry(store)
		envs[i] = e
	}
	refs := []naming.ImageReference{first, second}
	signers := []string{registrytest.DefaultPublisher, other}
	params := make([]json.RawMessage, 2)
	for i := range params {
		params[i] = rawParams(t, api.ImagePullParams{Reference: refs[i].String(), NoCount: true})
	}
	results := make([]*api.RPCError, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range envs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, results[i] = envs[i].s.dispatch(context.Background(), &api.Request{JSONRPC: "2.0", ID: 1, Method: "Image.Pull",
				Params: params[i]}, nil, nil)
		}()
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, r := range results {
		if r == nil {
			require.Equal(t, -1, winner, "both pulls succeeded")
			winner = i
		}
	}
	require.NotEqual(t, -1, winner, "neither pull succeeded: %v", results)
	loser := 1 - winner
	require.Contains(t, results[loser].Message, "nothing was pulled")
	_, _, err = envs[loser].imgs.Resolve(refs[loser].Name() + ":" + refs[loser].Tag)
	require.Error(t, err)
	remembered, err := attest.LoadSigners(store.Signers)
	require.NoError(t, err)
	got, ok := remembered.Get(first)
	require.True(t, ok)
	require.Equal(t, signers[winner], got.String())
}

// First pulls of two repositories through daemons that share the signing
// directory, at once, remember both signers.
func TestImagePullConcurrentFirstPullsOfTwoRepositoriesRememberBoth(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	reg := registrytest.New()
	defer reg.Close()
	refs := make([]naming.ImageReference, 2)
	for i, repo := range []string{"web", "api"} {
		ref, rec := pushImageTo(t, reg, repo, "v1", 7+4*i)
		signImage(t, vs, ref, rec)
		refs[i] = ref
	}
	store := attest.StoreIn(t.TempDir())
	useTestSigstore(&store, vs)
	envs := make([]*faultEnv, 2)
	params := make([]json.RawMessage, 2)
	for i := range envs {
		e := newFaultEnv(t)
		blobs, err := cas.New(t.TempDir())
		require.NoError(t, err)
		e.s.recipes = blobs
		e.s.EnableRegistry(store)
		envs[i] = e
		params[i] = rawParams(t, api.ImagePullParams{Reference: refs[i].String(), NoCount: true})
	}
	results := make([]*api.RPCError, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range envs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, results[i] = envs[i].s.dispatch(context.Background(), &api.Request{JSONRPC: "2.0", ID: 1, Method: "Image.Pull", Params: params[i]}, nil, nil)
		}()
	}
	close(start)
	wg.Wait()
	for i, r := range results {
		require.Nil(t, r, refs[i].String())
	}
	signers, err := attest.LoadSigners(store.Signers)
	require.NoError(t, err)
	for _, ref := range refs {
		got, ok := signers.Get(ref)
		require.True(t, ok, "the signer of %s was lost", ref)
		require.Equal(t, registrytest.DefaultPublisher, got.String())
	}
}
