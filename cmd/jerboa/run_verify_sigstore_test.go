package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/stretchr/testify/assert"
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

// pushedImage is an image pushed to a test registry: its reference, its
// recipe digest and bytes, and the disk the recipe names.
type pushedImage struct {
	ref    naming.ImageReference
	recipe string
	data   []byte
	disk   string
}

// pushTestImage records a small disk image whose bytes depend on seed and
// pushes it to reg as alice/web:tag, without attestations.
func pushTestImage(t *testing.T, reg *registrytest.Server, tag string, seed int) pushedImage {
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
	ref, err := naming.ParseImageReference(reg.Host() + "/alice/web:" + tag)
	require.NoError(t, err)
	_, err = transfer.Push(ctx, transfer.PushOptions{Client: client.New(ref.Registry), Token: "t", Ref: ref, Store: local, Recipe: rec})
	require.NoError(t, err)
	recData, err := local.ReadBytes(rec)
	require.NoError(t, err)
	return pushedImage{ref: ref, recipe: rec, data: recData, disk: digest}
}

type testSigner func(context.Context, []byte) ([]byte, error)

func (f testSigner) Sign(ctx context.Context, statement []byte) ([]byte, error) {
	return f(ctx, statement)
}

// signTestImage uploads an SBOM attestation of img signed by vs as the
// workflow the registry records as its publisher.
func signTestImage(t *testing.T, vs *ca.VirtualSigstore, img pushedImage) {
	t.Helper()
	workflow := "https://github.com/" + registrytest.DefaultPublisher + "@refs/heads/main"
	signer := testSigner(func(_ context.Context, statement []byte) ([]byte, error) {
		return attesttest.SignedBundle(t, vs, workflow, attest.GitHubIssuer, statement, time.Now()), nil
	})
	_, err := attest.Publish(context.Background(), client.New(img.ref.Registry), "t", img.ref, img.recipe,
		[]attest.Predicate{{Type: attest.SBOMType, Body: []byte(`{"bomFormat":"CycloneDX"}`)}}, signer)
	require.NoError(t, err)
}

// useVirtualSigstore makes the CLI verify against vs for the test.
func useVirtualSigstore(t *testing.T, vs *ca.VirtualSigstore) {
	t.Helper()
	saved := signingStore
	signingStore = func() attest.Store {
		st := saved()
		st.Trust = func(context.Context) (root.TrustedMaterial, error) { return vs, nil }
		st.Checks = &attest.Checks{VerifierOptions: []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1)}}
		return st
	}
	t.Cleanup(func() { signingStore = saved })
}

// storedDaemon is a fake daemon that stores img as pulled: its manifest
// records the recipe, which Image.Recipe returns.
func storedDaemon(t *testing.T, img pushedImage, diskDigest string) *fdDaemon {
	t.Helper()
	return fdNew(t).
		on("Image.Get", fdOK(api.ImageManifestResult{Name: img.ref.Name(), Tag: img.ref.Tag, DiskDigest: diskDigest, Recipe: img.recipe})).
		on("Image.Recipe", fdOK(json.RawMessage(img.data))).
		on("VM.Run", fdOK(api.VMInfo{ID: "vm-1", State: "running"}))
}

// run --verify checks a pulled image's Sigstore signatures as jerboa pull
// does, so an official image signed in CI runs under --verify enforce; an
// unsigned one, one whose signer breaks the policy, or one whose recipe does
// not name its disk does not run.
func TestRunVerifyChecksSigstoreSignaturesOfPulledImages(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	useVirtualSigstore(t, vs)
	reg := registrytest.New()
	defer reg.Close()
	signed := pushTestImage(t, reg, "v1", 7)
	signTestImage(t, vs, signed)
	unsigned := pushTestImage(t, reg, "v2", 11)

	t.Run("a signed image runs", func(t *testing.T) {
		d := storedDaemon(t, signed, signed.disk)
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", signed.ref.String())
		require.NoError(t, res.err, "stderr: %s", res.stderr)
		var p api.RunParams
		d.params("VM.Run", 0, &p)
		assert.Equal(t, signed.disk, p.ExpectedDigest, "the run is not bound to the disk that was verified")
	})
	t.Run("an unsigned image does not run", func(t *testing.T) {
		d := storedDaemon(t, unsigned, unsigned.disk)
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", unsigned.ref.String())
		fdRequireCleanFailure(t, res, "verify", "fails its signature check")
		assert.Zero(t, d.count("VM.Run"))
	})
	t.Run("warn runs an unsigned image with a warning", func(t *testing.T) {
		d := storedDaemon(t, unsigned, unsigned.disk)
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "warn", unsigned.ref.String())
		require.NoError(t, res.err)
		assert.Equal(t, 1, d.count("VM.Run"))
		assert.Contains(t, res.stderr, "fails its signature check")
	})
	t.Run("the policy's rule applies", func(t *testing.T) {
		d := storedDaemon(t, signed, signed.disk)
		home := fdIsolate(t)
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".jerboa"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".jerboa", "policy.json"),
			[]byte(`{"require":[{"registry":"`+reg.Host()+`","namespace":"alice","identity":"alice/images"}]}`), 0o600))
		res := fdRunHere(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", signed.ref.String())
		fdRequireCleanFailure(t, res, "is not signed by alice/images (the policy)")
		assert.Zero(t, d.count("VM.Run"))
	})
	t.Run("a recipe that names another disk does not run", func(t *testing.T) {
		d := storedDaemon(t, signed, "sha256:"+strings.Repeat("cd", 32))
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", signed.ref.String())
		fdRequireCleanFailure(t, res, "names disk")
		assert.Zero(t, d.count("VM.Run"))
	})
	t.Run("a recipe other than the recorded one does not run", func(t *testing.T) {
		mixed := signed
		mixed.data = unsigned.data
		d := storedDaemon(t, mixed, signed.disk)
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", signed.ref.String())
		fdRequireCleanFailure(t, res, "the daemon holds recipe")
		assert.Zero(t, d.count("VM.Run"))
	})
	t.Run("a registry that does not answer is named", func(t *testing.T) {
		// A pulled image tagged here under a registry that is not running
		// (jerboa tag ... localhost:5000/...): its signatures are looked up
		// there, and the error says so instead of a bare dial error.
		moved := signed
		ref, err := naming.ParseImageReference("127.0.0.1:1/alice/web:v1")
		require.NoError(t, err)
		moved.ref = ref
		d := storedDaemon(t, moved, signed.disk)
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", ref.String())
		fdRequireCleanFailure(t, res, "verify", "the registry 127.0.0.1:1 did not answer", "jerboa sign")
		assert.Zero(t, d.count("VM.Run"))
	})
	t.Run("a server that answers but is not a registry is named", func(t *testing.T) {
		// localhost:5000 on a Mac is AirPlay: it answers 403 without the
		// registry's error body. The name points at something that is not
		// the registry the image came from, as when nothing answers.
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Forbidden", http.StatusForbidden)
		}))
		t.Cleanup(other.Close)
		host := strings.TrimPrefix(other.URL, "http://")
		moved := signed
		ref, err := naming.ParseImageReference(host + "/alice/web:v1")
		require.NoError(t, err)
		moved.ref = ref
		d := storedDaemon(t, moved, signed.disk)
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", ref.String())
		fdRequireCleanFailure(t, res, "verify", "the server at "+host+" answered HTTP 403 (Forbidden), not as a Jerboa registry",
			"looked up at the registry its name points to", "jerboa sign")
		assert.Zero(t, d.count("VM.Run"))
	})
	t.Run("a local image without a recipe has no signature", func(t *testing.T) {
		d := fdNew(t).
			on("Image.Get", fdOK(api.ImageManifestResult{Name: "alice/web", Tag: "local", DiskDigest: signed.disk})).
			on("VM.Run", fdOK(api.VMInfo{ID: "vm-1"}))
		res := fdRun(t, d.endpoint, "run", "--pull", "never", "--verify", "enforce", "alice/web:local")
		fdRequireCleanFailure(t, res, "no signature found for alice/web:local", "not pulled from a registry")
		assert.Zero(t, d.count("VM.Run"))
	})
}

// registry verify --output json prints the subject and the attestations that
// verified, as JSON and nothing else on stdout.
func TestRegistryVerifyJSON(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	useVirtualSigstore(t, vs)
	reg := registrytest.New()
	defer reg.Close()
	signed := pushTestImage(t, reg, "v1", 7)
	signTestImage(t, vs, signed)

	res := fdExec(t, "", "registry", "verify", "--output", "json", signed.ref.String())
	require.NoError(t, res.err, "stderr: %s", res.stderr)
	var out struct {
		Subject      string `json:"subject"`
		Attestations []struct {
			Predicate string `json:"predicate"`
			Signer    string `json:"signer"`
		} `json:"attestations"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &out), res.stdout)
	assert.True(t, strings.HasPrefix(out.Subject, "sha256:"), out.Subject)
	require.NotEmpty(t, out.Attestations)
	assert.NotEmpty(t, out.Attestations[0].Signer)

	res = fdExec(t, "", "registry", "verify", signed.ref.String())
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "Verified "+out.Subject)
}
