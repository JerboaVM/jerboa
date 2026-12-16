package attest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/stretchr/testify/require"
)

const (
	subject  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	other    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	workflow = "https://github.com/acme/app/.github/workflows/publish.yml@refs/heads/main"
	// testName is the repository the test statements are about.
	testName = "registry.jerboa.dev/acme/app"
)

func statement(t *testing.T, digest string) []byte {
	t.Helper()
	data, err := NewStatement(testName, digest, SBOMType, []byte(`{"bomFormat":"CycloneDX"}`))
	require.NoError(t, err)
	return data
}

func TestStatement(t *testing.T) {
	data := statement(t, subject)
	var st Statement
	require.NoError(t, json.Unmarshal(data, &st))
	require.Equal(t, StatementType, st.Type)
	require.Equal(t, []Subject{{Name: "registry.jerboa.dev/acme/app", Digest: map[string]string{"sha256": strings.Repeat("a", 64)}}}, st.Subject)
	require.Equal(t, SBOMType, st.PredicateType)

	_, err := NewStatement("x", "sha256:nope", SBOMType, []byte(`{}`))
	require.ErrorContains(t, err, "invalid subject digest")
	_, err = NewStatement("x", subject, SBOMType, []byte(`{`))
	require.ErrorContains(t, err, "not JSON")
}

func TestProvenance(t *testing.T) {
	for k, v := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "acme/app",
		"GITHUB_REPOSITORY_ID": "1", "GITHUB_REPOSITORY_OWNER_ID": "2", "GITHUB_SHA": "abc123", "GITHUB_REF": "refs/heads/main",
		"GITHUB_WORKFLOW_REF": "acme/app/.github/workflows/publish.yml@refs/heads/main", "GITHUB_RUN_ID": "99",
		"GITHUB_RUN_ATTEMPT": "2", "GITHUB_EVENT_NAME": "push", "RUNNER_ENVIRONMENT": "github-hosted",
	} {
		t.Setenv(k, v)
	}
	g, err := GitHubFromEnv()
	require.NoError(t, err)
	data, err := g.Provenance()
	require.NoError(t, err)
	var p struct {
		BuildDefinition struct {
			BuildType          string `json:"buildType"`
			ExternalParameters struct {
				Workflow map[string]string `json:"workflow"`
			} `json:"externalParameters"`
			ResolvedDependencies []struct {
				URI    string            `json:"uri"`
				Digest map[string]string `json:"digest"`
			} `json:"resolvedDependencies"`
		} `json:"buildDefinition"`
		RunDetails struct {
			Builder  map[string]string `json:"builder"`
			Metadata map[string]string `json:"metadata"`
		} `json:"runDetails"`
	}
	require.NoError(t, json.Unmarshal(data, &p))
	require.Equal(t, GitHubBuildType, p.BuildDefinition.BuildType)
	require.Equal(t, map[string]string{"ref": "refs/heads/main", "repository": "https://github.com/acme/app", "path": ".github/workflows/publish.yml"},
		p.BuildDefinition.ExternalParameters.Workflow)
	require.Equal(t, "git+https://github.com/acme/app@refs/heads/main", p.BuildDefinition.ResolvedDependencies[0].URI)
	require.Equal(t, "abc123", p.BuildDefinition.ResolvedDependencies[0].Digest["gitCommit"])
	require.Equal(t, workflow, p.RunDetails.Builder["id"])
	require.Equal(t, "https://github.com/acme/app/actions/runs/99/attempts/2", p.RunDetails.Metadata["invocationId"])

	t.Setenv("GITHUB_ACTIONS", "")
	_, err = GitHubFromEnv()
	require.ErrorContains(t, err, "not one")
}

func TestParseIdentity(t *testing.T) {
	for in, want := range map[string]Identity{
		"acme/app":                               {Repository: "acme/app"},
		"acme/app/.github/workflows/publish.yml": {Repository: "acme/app", Workflow: ".github/workflows/publish.yml"},
		"acme/app/.github/workflows/publish.yml@refs/heads/main": {Repository: "acme/app", Workflow: ".github/workflows/publish.yml", Ref: "refs/heads/main"},
	} {
		got, err := ParseIdentity(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got)
		require.Equal(t, in, got.String())
	}
	for _, bad := range []string{"acme", "acme/app@refs/heads/main", "acme/app/main.yml", "acme/app/.github/workflows/x.yml@main", "a b/c"} {
		_, err := ParseIdentity(bad)
		require.Error(t, err, bad)
	}
}

func TestVerify(t *testing.T) {
	vs := virtualSigstore(t)
	signed, err := vs.Attest(workflow, GitHubIssuer, statement(t, subject))
	require.NoError(t, err)
	stranger, err := vs.Attest("https://github.com/evil/app/.github/workflows/publish.yml@refs/heads/main", GitHubIssuer, statement(t, subject))
	require.NoError(t, err)

	for _, id := range []string{"acme/app", "acme/app/.github/workflows/publish.yml", "acme/app/.github/workflows/publish.yml@refs/heads/main"} {
		identity, err := ParseIdentity(id)
		require.NoError(t, err)
		got, err := Verify(vs, testName, subject, identity, []verify.SignedEntity{stranger, signed})
		require.NoError(t, err, id)
		require.Len(t, got, 1)
		require.Equal(t, SBOMType, got[0].PredicateType)
		require.Equal(t, workflow, got[0].Signer)
		require.JSONEq(t, string(statement(t, subject)), string(got[0].Statement))
	}

	for _, id := range []string{"acme/application", "acme/app/.github/workflows/other.yml", "acme/app/.github/workflows/publish.yml@refs/heads/dev"} {
		identity, err := ParseIdentity(id)
		require.NoError(t, err)
		_, err = Verify(vs, testName, subject, identity, []verify.SignedEntity{signed})
		require.ErrorContains(t, err, "is signed by "+id, id)
	}

	identity, _ := ParseIdentity("acme/app")
	_, err = Verify(vs, testName, other, identity, []verify.SignedEntity{signed})
	require.ErrorContains(t, err, "no attestation of "+other)
	_, err = Verify(vs, testName, subject, identity, nil)
	require.ErrorContains(t, err, "has no attestations")

	// Another issuer certifying the same workflow URL is not GitHub.
	forged, err := vs.Attest(workflow, "https://accounts.example.com", statement(t, subject))
	require.NoError(t, err)
	_, err = Verify(vs, testName, subject, identity, []verify.SignedEntity{forged})
	require.Error(t, err)
}

func TestParseBundle(t *testing.T) {
	_, err := ParseBundle([]byte(`{}`))
	require.Error(t, err)
	_, err = ParseBundle(make([]byte, MaxBundle+1))
	require.ErrorContains(t, err, "limit")
	data, err := os.ReadFile(filepath.Join("testdata", "bundle.json"))
	require.NoError(t, err)
	b, err := ParseBundle(data)
	require.NoError(t, err)
	require.True(t, b.MinVersion("0.1"))
}

func TestPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	p, err := LoadPolicy(path)
	require.NoError(t, err)
	id, ok, err := p.For("registry.jerboa.dev", "jerboa")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Identity{Repository: "AitorConS/jerboa-images", Workflow: ".github/workflows/publish.yml", Ref: "refs/heads/main"}, id)
	_, ok, _ = p.For("registry.jerboa.dev", "acme")
	require.False(t, ok)

	require.NoError(t, os.WriteFile(path, []byte(`{"require":[
		{"namespace":"acme","identity":"acme/infra"},
		{"registry":"localhost:8787","namespace":"dev","identity":"acme/dev"},
		{"namespace":"jerboa","identity":"evil/images"}]}`), 0o600))
	p, err = LoadPolicy(path)
	require.NoError(t, err)
	id, ok, _ = p.For("registry.jerboa.dev", "acme")
	require.True(t, ok)
	require.Equal(t, "acme/infra", id.String())
	_, ok, _ = p.For("registry.jerboa.dev", "dev")
	require.False(t, ok)
	id, _, _ = p.For("localhost:8787", "dev")
	require.Equal(t, "acme/dev", id.String())
	// The official rule cannot be replaced.
	id, _, _ = p.For("registry.jerboa.dev", "jerboa")
	require.Equal(t, Official.Identity, id.String())

	require.NoError(t, os.WriteFile(path, []byte(`{"require":[{"namespace":"acme","identity":"nope"}]}`), 0o600))
	_, err = LoadPolicy(path)
	require.ErrorContains(t, err, "identity")
	require.NoError(t, os.WriteFile(path, []byte(`{"rules":[]}`), 0o600))
	_, err = LoadPolicy(path)
	require.ErrorContains(t, err, "unknown field")
}

func TestVerifyListed(t *testing.T) {
	vs := virtualSigstore(t)
	signed, err := vs.Attest(workflow, GitHubIssuer, statement(t, subject))
	require.NoError(t, err)
	const recorded = "acme/app/.github/workflows/publish.yml"

	// Each against the workflow the registry recorded for it.
	got, err := VerifyListed(vs, testName, subject, nil, []Listed{{Identity: recorded, Entity: signed}})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, recorded, got[0].Identity.String())

	// A certificate for another workflow than the one that uploaded it fails,
	// as does a record that names no workflow.
	for _, r := range []string{"acme/app/.github/workflows/other.yml", "evil/app/.github/workflows/publish.yml", "acme/app", "", "nonsense"} {
		_, err = VerifyListed(vs, testName, subject, nil, []Listed{{Identity: r, Entity: signed}})
		require.ErrorContains(t, err, "signed by the workflow that uploaded it", r)
	}
	// One that verifies among others is enough.
	got, err = VerifyListed(vs, testName, subject, nil, []Listed{{Identity: "evil/app/.github/workflows/x.yml", Entity: signed}, {Identity: recorded, Entity: signed}})
	require.NoError(t, err)
	require.Len(t, got, 1)

	// A wanted identity overrides the records.
	want, _ := ParseIdentity("acme/app/.github/workflows/publish.yml@refs/heads/main")
	got, err = VerifyListed(vs, testName, subject, &want, []Listed{{Identity: "evil/app/.github/workflows/x.yml", Entity: signed}})
	require.NoError(t, err)
	require.Equal(t, want, got[0].Identity)
	want, _ = ParseIdentity("acme/other")
	_, err = VerifyListed(vs, testName, subject, &want, []Listed{{Identity: recorded, Entity: signed}})
	require.Error(t, err)

	_, err = VerifyListed(vs, testName, subject, nil, nil)
	require.ErrorIs(t, err, ErrUnsigned)
	_, err = VerifyListed(vs, testName, subject, &want, nil)
	require.ErrorIs(t, err, ErrUnsigned)
}

func TestSigners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jerboa", "signers.json")
	s, err := LoadSigners(path)
	require.NoError(t, err)
	ref := naming.ImageReference{Registry: "registry.jerboa.dev", Namespace: "acme", Repository: "web", Tag: "v1"}
	_, ok := s.Get(ref)
	require.False(t, ok)

	id, _ := ParseIdentity("acme/images/.github/workflows/publish.yml@refs/tags/v1")
	require.NoError(t, s.Remember(ref, id))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	s, err = LoadSigners(path)
	require.NoError(t, err)
	got, ok := s.Get(naming.ImageReference{Registry: "registry.jerboa.dev", Namespace: "acme", Repository: "web", Digest: subject})
	require.True(t, ok)
	require.Equal(t, "acme/images/.github/workflows/publish.yml", got.String(), "the ref is not remembered")
	require.Equal(t, [][2]string{{"registry.jerboa.dev/acme/web", "acme/images/.github/workflows/publish.yml"}}, s.List())

	ok, err = s.Forget("registry.jerboa.dev/acme/other")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = s.Forget("registry.jerboa.dev/acme/web")
	require.NoError(t, err)
	require.True(t, ok)
	s, err = LoadSigners(path)
	require.NoError(t, err)
	require.Empty(t, s.List())

	require.NoError(t, os.WriteFile(path, []byte(`{"signers":{"x/a/b":"not an identity"}}`), 0o600))
	_, err = LoadSigners(path)
	require.Error(t, err)
}

// A statement signed by the expected workflow counts only for the repository
// it names and only with a predicate jerboa publishes, whether the identity
// is pinned or taken from the registry's record.
func TestVerifyRequiresTheStatementToBeAboutTheRepository(t *testing.T) {
	vs := virtualSigstore(t)
	const recorded = "acme/app/.github/workflows/publish.yml"
	want, err := ParseIdentity(recorded)
	require.NoError(t, err)
	sign := func(name, predicateType string) verify.SignedEntity {
		st, err := NewStatement(name, subject, predicateType, []byte(`{}`))
		require.NoError(t, err)
		e, err := vs.Attest(workflow, GitHubIssuer, st)
		require.NoError(t, err)
		return e
	}
	for what, e := range map[string]verify.SignedEntity{
		"another repository":     sign("registry.jerboa.dev/acme/other", SBOMType),
		"another registry":       sign("evil.example/acme/app", SBOMType),
		"an unrelated predicate": sign(testName, "https://example.com/anything/v1"),
	} {
		_, err := Verify(vs, testName, subject, want, []verify.SignedEntity{e})
		require.Error(t, err, what)
		_, err = VerifyListed(vs, testName, subject, &want, []Listed{{Identity: recorded, Entity: e}})
		require.Error(t, err, what)
		_, err = VerifyListed(vs, testName, subject, nil, []Listed{{Identity: recorded, Entity: e}})
		require.Error(t, err, what)
	}
	for _, predicateType := range []string{ProvenanceType, SBOMType} {
		got, err := VerifyListed(vs, testName, subject, nil, []Listed{{Identity: recorded, Entity: sign(testName, predicateType)}})
		require.NoError(t, err)
		require.Equal(t, predicateType, got[0].PredicateType)
	}

	// A statement with a second subject is refused too.
	two := []byte(`{"_type":"https://in-toto.io/Statement/v1","subject":[` +
		`{"name":"` + testName + `","digest":{"sha256":"` + strings.TrimPrefix(subject, "sha256:") + `"}},` +
		`{"name":"registry.jerboa.dev/acme/other","digest":{"sha256":"` + strings.TrimPrefix(subject, "sha256:") + `"}}],` +
		`"predicateType":"` + SBOMType + `","predicate":{}}`)
	e, err := vs.Attest(workflow, GitHubIssuer, two)
	require.NoError(t, err)
	_, err = Verify(vs, testName, subject, want, []verify.SignedEntity{e})
	require.ErrorContains(t, err, "2 subjects")
}

// The identity requires the certificate's source repository claim, so a job
// in another repository that calls the expected workflow (certified under
// the same SAN) is refused. The private Sigstore instance cannot issue that
// claim, so the certificate identity is checked against certificate
// summaries directly.
func TestSourceRepositoryClaim(t *testing.T) {
	require.True(t, requireSourceRepository)
	for _, s := range []string{"acme/app", "acme/app/.github/workflows/publish.yml", "acme/app/.github/workflows/publish.yml@refs/heads/main"} {
		id, err := ParseIdentity(s)
		require.NoError(t, err)
		cert, err := id.certificate()
		require.NoError(t, err)
		summary := func(source string) certificate.Summary {
			return certificate.Summary{SubjectAlternativeName: workflow, Extensions: certificate.Extensions{
				Issuer: GitHubIssuer, SourceRepositoryURI: source,
			}}
		}
		require.NoError(t, cert.Verify(summary("https://github.com/acme/app")), s)
		for _, source := range []string{"https://github.com/evil/fork", "", "https://github.com/acme/app-fork"} {
			require.Error(t, cert.Verify(summary(source)), s+" from "+source)
		}
	}
}

// The official rule and the remembered signers look a registry up by the
// same canonical name: every spelling of the default registry that parses
// finds both, and a spelling that finds neither does not parse.
func TestRegistrySpellingsFindTheSameRules(t *testing.T) {
	dir := t.TempDir()
	p, err := LoadPolicy(filepath.Join(dir, "policy.json"))
	require.NoError(t, err)
	signers, err := LoadSigners(filepath.Join(dir, "signers.json"))
	require.NoError(t, err)
	canonical, err := naming.ParseImageReference("registry.jerboa.dev/acme/web")
	require.NoError(t, err)
	id, err := ParseIdentity("acme/images/.github/workflows/publish.yml")
	require.NoError(t, err)
	require.NoError(t, signers.Remember(canonical, id))

	cases := map[string]bool{ // spelling -> parses
		"registry.jerboa.dev":       true,
		"REGISTRY.jerboa.DEV":       true,
		"registry.jerboa.dev.":      true,
		"registry.jerboa.dev:443":   true,
		"registry.jerboa.dev.:443":  true,
		"Registry.Jerboa.Dev.:443":  true,
		"registry.jerboa.dev:443.":  false,
		"registry.jerboa.dev:0443":  false,
		"registry.jerboa.dev:00443": false,
		"registry.jerboa.dev.:0443": false,
		"registry.jerboa.dev..":     false,
		"registry.jerboa.dev:443:":  false,
		"registry.jerboa.dev:+443":  false,
	}
	for host, parses := range cases {
		for _, ns := range []string{"jerboa", "acme"} {
			ref, err := naming.ParseImageReference(host + "/" + ns + "/web:v1")
			if !parses {
				require.Error(t, err, host)
				continue
			}
			require.NoError(t, err, host)
			require.Equal(t, naming.DefaultRegistry, ref.Registry, host)
			official, ok, err := p.For(ref.Registry, ref.Namespace)
			require.NoError(t, err, host)
			if ns == "jerboa" {
				require.True(t, ok, "%s: the official rule applies", host)
				require.Equal(t, Official.Identity, official.String(), host)
				continue
			}
			require.False(t, ok, host)
			got, ok := signers.Get(ref)
			require.True(t, ok, "%s: the remembered signer applies", host)
			require.Equal(t, id, got, host)
		}
	}

	// A caller or a rule that spells the registry another way is compared
	// canonically too, and one with no canonical spelling is refused.
	_, ok, err := p.For("REGISTRY.JERBOA.DEV.:443", "jerboa")
	require.NoError(t, err)
	require.True(t, ok)
	_, _, err = p.For("registry.jerboa.dev:0443", "jerboa")
	require.Error(t, err)
	path := filepath.Join(dir, "policy.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"require":[{"registry":"Localhost.:8787","namespace":"dev","identity":"acme/dev"}]}`), 0o600))
	p, err = LoadPolicy(path)
	require.NoError(t, err)
	got, ok, err := p.For("localhost:8787", "dev")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "acme/dev", got.String())
	// A rule whose registry has no canonical spelling makes the whole file
	// fail to load, and the error names the rule and what to write instead.
	require.NoError(t, os.WriteFile(path, []byte(`{"require":[
		{"namespace":"acme","identity":"acme/infra"},
		{"registry":"localhost:08787","namespace":"dev","identity":"acme/dev"}]}`), 0o600))
	_, err = LoadPolicy(path)
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, `rule 2 (namespace "dev")`)
	require.ErrorContains(t, err, `"localhost:08787"`)
	require.ErrorContains(t, err, "host:port")
}

// A signers file that a version with a looser spelling of registries wrote
// is read by canonical key: the canonical entry wins, another spelling counts
// only when the canonical one is missing, and saving respells it.
func TestSignersFileKeysAreReadCanonically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signers.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"signers":{
		"registry.jerboa.dev:443/acme/web": "evil/images",
		"registry.jerboa.dev/acme/web": "acme/images",
		"registry.jerboa.dev:443/acme/api": "acme/api",
		"registry.jerboa.dev:0443/acme/odd": "acme/odd"}}`), 0o600))
	s, err := LoadSigners(path)
	require.NoError(t, err)
	get := func(repo string) string {
		ref, err := naming.ParseImageReference("acme/" + repo)
		require.NoError(t, err)
		id, ok := s.Get(ref)
		if !ok {
			return ""
		}
		return id.String()
	}
	require.Equal(t, "acme/images", get("web"))
	require.Equal(t, "acme/api", get("api"))
	require.Equal(t, [][2]string{
		{"registry.jerboa.dev/acme/api", "acme/api"},
		{"registry.jerboa.dev/acme/web", "acme/images"},
		{"registry.jerboa.dev:0443/acme/odd", "acme/odd"},
	}, s.List())
	ok, err := s.Forget("registry.jerboa.dev:0443/acme/odd")
	require.NoError(t, err)
	require.True(t, ok, "a key with no canonical spelling can still be forgotten")
	ok, err = s.Forget("REGISTRY.JERBOA.DEV:443/acme/api")
	require.NoError(t, err)
	require.True(t, ok)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), ":443")
}

// Pulls in separate processes each load the file, verify, then remember a
// signer: each one remembered is in the file afterwards, though every copy
// was read before any of them wrote.
func TestSignersConcurrentRemembersKeepEveryEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jerboa", "signers.json")
	const n = 24
	stale := make([]*Signers, n)
	for i := range stale {
		s, err := LoadSigners(path)
		require.NoError(t, err)
		stale[i] = s
	}
	id, err := ParseIdentity("acme/images/.github/workflows/publish.yml")
	require.NoError(t, err)
	errs := make(chan error, n)
	start := make(chan struct{})
	for i, s := range stale {
		go func() {
			<-start
			ref := naming.ImageReference{Registry: naming.DefaultRegistry, Namespace: "acme", Repository: fmt.Sprintf("web%d", i)}
			errs <- s.Remember(ref, id)
		}()
	}
	close(start)
	for range stale {
		require.NoError(t, <-errs)
	}
	s, err := LoadSigners(path)
	require.NoError(t, err)
	require.Len(t, s.List(), n)

	// A Forget from a stale copy drops only its own entry.
	ok, err := stale[0].Forget("registry.jerboa.dev/acme/web1")
	require.NoError(t, err)
	require.True(t, ok)
	s, err = LoadSigners(path)
	require.NoError(t, err)
	require.Len(t, s.List(), n-1)
}

// Two first pulls of one repository, signed by different workflows, both
// try to remember their signer from copies read before either wrote: one is
// remembered, the other is refused and changes nothing, and remembering the
// signer already there again is no change.
func TestSignersConcurrentRemembersOfOneRepositoryKeepTheFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jerboa", "signers.json")
	ref := naming.ImageReference{Registry: naming.DefaultRegistry, Namespace: "acme", Repository: "web"}
	ids := make([]Identity, 2)
	stale := make([]*Signers, 2)
	for i, wf := range []string{"acme/images/.github/workflows/publish.yml", "evil/images/.github/workflows/publish.yml"} {
		id, err := ParseIdentity(wf)
		require.NoError(t, err)
		ids[i] = id
		s, err := LoadSigners(path)
		require.NoError(t, err)
		stale[i] = s
	}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range stale {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = stale[i].Remember(ref, ids[i])
		}()
	}
	close(start)
	wg.Wait()

	s, err := LoadSigners(path)
	require.NoError(t, err)
	got, ok := s.Get(ref)
	require.True(t, ok)
	winner := 0
	if got == ids[1] {
		winner = 1
	}
	require.Equal(t, ids[winner], got)
	require.NoError(t, errs[winner])
	require.ErrorIs(t, errs[1-winner], ErrSignerRemembered)
	require.ErrorContains(t, errs[1-winner], "jerboa registry signers forget registry.jerboa.dev/acme/web")

	require.NoError(t, stale[1-winner].Remember(ref, ids[winner]), "remembering the same signer again is no change")
	require.ErrorIs(t, stale[winner].Remember(ref, ids[1-winner]), ErrSignerRemembered)
	ok, err = s.Forget("registry.jerboa.dev/acme/web")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, stale[1-winner].Remember(ref, ids[1-winner]), "after forget, another signer can be remembered")
}

// Attestations of one image that fail a check for the same reason (its
// provenance and its SBOM signed by another workflow) state that reason
// once, on one line.
func TestVerifyStatesEachCauseOnce(t *testing.T) {
	vs := virtualSigstore(t)
	a, err := vs.Attest(workflow, GitHubIssuer, statement(t, subject))
	require.NoError(t, err)
	b, err := vs.Attest(workflow, GitHubIssuer, statement(t, subject))
	require.NoError(t, err)
	identity, err := ParseIdentity("foo/bar")
	require.NoError(t, err)
	_, err = Verify(vs, testName, subject, identity, []verify.SignedEntity{a, b})
	require.Error(t, err)
	msg := err.Error()
	require.NotContains(t, msg, "\n")
	require.Equal(t, 1, strings.Count(msg, "expected SAN value"), msg)
}
