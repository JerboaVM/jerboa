//go:build linux || (darwin && arm64)

package apiserver

import (
	"encoding/json"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/registry/attest"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/registrytest"
)

// A pull keeps the SBOM its publisher signed with the image, so
// jerboa images sbom shows it, as the pull's "provenance and sbom" line
// promises; an unsigned image has none, and says so.
func TestImagePullKeepsTheSignedSBOM(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	signedRef, signedRecipe := pushImage(t, reg, "signed", 3)
	signImage(t, vs, signedRef, signedRecipe)
	unsignedRef, _ := pushImageTo(t, reg, "plain", "unsigned", 5)

	e := newFaultEnv(t)
	blobs, err := cas.New(t.TempDir())
	require.NoError(t, err)
	store := attest.StoreIn(t.TempDir())
	useTestSigstore(&store, vs)
	e.s.recipes = blobs
	e.s.EnableRegistry(store)

	_, rpcErr := e.call("Image.Pull", api.ImagePullParams{Reference: signedRef.String(), NoCount: true})
	require.Nil(t, rpcErr)
	got, rpcErr := e.call("Image.SBOM", map[string]string{"ref": signedRef.Name() + ":signed"})
	require.Nil(t, rpcErr)
	data, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, `{"bomFormat":"CycloneDX"}`, string(data))

	_, rpcErr = e.call("Image.Pull", api.ImagePullParams{Reference: unsignedRef.String(), NoCount: true})
	require.Nil(t, rpcErr)
	_, rpcErr = e.call("Image.SBOM", map[string]string{"ref": unsignedRef.Name() + ":unsigned"})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "has no SBOM: it was pulled unsigned")
}
