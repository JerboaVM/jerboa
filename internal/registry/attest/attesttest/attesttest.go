// Package attesttest signs attestations with a private Sigstore instance
// and writes them as the bundles a registry stores, for tests of the code
// that verifies them. It does not import attest, so attest's own tests can
// use it. Tests in other packages verify such bundles through an
// attest.Store whose Checks ask only for what that instance gives
// (a transparency log entry and an observer timestamp).
package attesttest

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

// bundleMediaType is attest.BundleMediaType.
const bundleMediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// SignedBundle signs statement as signer (a workflow URL) and returns the
// attestation as the Sigstore bundle a registry stores, with the signature
// logged at the given time.
func SignedBundle(t testing.TB, vs *ca.VirtualSigstore, signer, issuer string, statement []byte, at time.Time) []byte {
	t.Helper()
	e, err := vs.AttestAtTime(signer, issuer, statement, at, true)
	require.NoError(t, err)
	return encodeBundle(t, e)
}

// encodeBundle writes a signed entity in the bundle format, field by field.
func encodeBundle(t testing.TB, e *ca.TestEntity) []byte {
	t.Helper()
	vc, err := e.VerificationContent()
	require.NoError(t, err)
	sc, err := e.SignatureContent()
	require.NoError(t, err)
	env := sc.EnvelopeContent().RawEnvelope()
	sig, err := base64.StdEncoding.DecodeString(env.Signatures[0].Sig)
	require.NoError(t, err)
	payload, err := env.DecodeB64Payload()
	require.NoError(t, err)
	entries, err := e.TlogEntries()
	require.NoError(t, err)
	var tlogs []json.RawMessage
	for _, entry := range entries {
		data, err := protojson.Marshal(entry.TransparencyLogEntry())
		require.NoError(t, err)
		// The test instance leaves out what a bundle read back must state:
		// the kind of the log entry.
		var fields map[string]any
		require.NoError(t, json.Unmarshal(data, &fields))
		fields["kindVersion"] = map[string]string{"kind": "dsse", "version": "0.0.1"}
		data, err = json.Marshal(fields)
		require.NoError(t, err)
		tlogs = append(tlogs, data)
	}
	stamps, err := e.Timestamps()
	require.NoError(t, err)
	var rfc3161 []map[string][]byte
	for _, s := range stamps {
		rfc3161 = append(rfc3161, map[string][]byte{"signedTimestamp": s})
	}
	data, err := json.Marshal(map[string]any{
		"mediaType": bundleMediaType,
		"verificationMaterial": map[string]any{
			"certificate":               map[string][]byte{"rawBytes": vc.Certificate().Raw},
			"tlogEntries":               tlogs,
			"timestampVerificationData": map[string]any{"rfc3161Timestamps": rfc3161},
		},
		"dsseEnvelope": map[string]any{
			"payload":     payload,
			"payloadType": env.PayloadType,
			"signatures":  []map[string]any{{"sig": sig, "keyid": env.Signatures[0].KeyID}},
		},
	})
	require.NoError(t, err)
	return data
}
