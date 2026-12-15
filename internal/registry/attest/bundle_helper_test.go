package attest

import (
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/registry/attest/attesttest"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/stretchr/testify/require"
)

// testChecks are what sigstore-go's test instance gives a signature.
var testChecks = Checks{VerifierOptions: []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1)}}

// virtualSigstore returns a private Sigstore instance to sign and verify
// with. It issues no certificate transparency entries and its certificates
// carry no source repository claim, so the verifier is told not to ask for
// either for the length of the test (TestSourceRepositoryClaim covers the
// claim).
func virtualSigstore(t *testing.T) *ca.VirtualSigstore {
	t.Helper()
	saved, savedRepo := verifierOptions, requireSourceRepository
	verifierOptions, requireSourceRepository = testChecks.VerifierOptions, testChecks.SourceRepository
	t.Cleanup(func() { verifierOptions, requireSourceRepository = saved, savedRepo })
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	return vs
}

func signedBundle(t *testing.T, vs *ca.VirtualSigstore, signer, issuer string, statement []byte, at time.Time) []byte {
	t.Helper()
	return attesttest.SignedBundle(t, vs, signer, issuer, statement, at)
}

func TestBundleHelperRoundTrips(t *testing.T) {
	vs := virtualSigstore(t)
	data := signedBundle(t, vs, workflow, GitHubIssuer, statement(t, subject), time.Now().Add(5*time.Minute))
	b, err := ParseBundle(data)
	require.NoError(t, err)
	id, err := ParseIdentity("acme/app")
	require.NoError(t, err)
	got, err := Verify(vs, testName, subject, id, []verify.SignedEntity{b})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, workflow, got[0].Signer)
}
