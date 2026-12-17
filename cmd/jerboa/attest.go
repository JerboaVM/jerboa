package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/registry/attest"
	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/credentials"
)

// Images trusted publishers push from GitHub Actions are signed with
// Sigstore (attestations of their provenance and SBOM). Pulls verify every
// image that has attestations: against the policy's rule for its namespace,
// else the signer remembered for its repository, else the workflow the
// registry recorded as their uploader, which is then remembered. See
// internal/registry/attest.

func sigstoreCacheDir() string { return filepath.Join(signingStorePath(), "sigstore") }

func policyPath() string { return filepath.Join(signingStorePath(), "policy.json") }

func signersPath() string { return filepath.Join(signingStorePath(), "signers.json") }

// predicateNames are the short names of the predicates jerboa signs.
var predicateNames = map[string]string{attest.ProvenanceType: "provenance", attest.SBOMType: "sbom"}

func predicateName(t string) string {
	if n, ok := predicateNames[t]; ok {
		return n
	}
	return t
}

// shouldSign decides whether a push signs: --sign when given, otherwise
// whenever a trusted publisher pushes (cred is the GitHub Actions OIDC
// token) to a registry that stores attestations. Registries take
// attestations from trusted publishers only: the workflow their OIDC token
// names is the identity pulls expect the signatures to have.
func shouldSign(cmd *cobra.Command, sign bool, d client.Discovery, host, cred string) (bool, error) {
	explicit := cmd.Flags().Changed("sign")
	if explicit && !sign {
		return false, nil
	}
	if !credentials.InGitHubActions() {
		if explicit {
			return false, errors.New("--sign signs with the OIDC token of a GitHub Actions job: run it in a job with permissions: id-token: write")
		}
		return false, nil
	}
	if cred != credentials.GitHubActions {
		const why = "only trusted publishers sign: push with the job's OIDC token (no " + credentials.EnvToken + ") from a workflow the namespace trusts"
		if explicit {
			return false, errors.New(why)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "note: pushing without signing; %s\n", why)
		return false, nil
	}
	if !d.Supports(client.FeatureAttestations) {
		if explicit {
			return false, fmt.Errorf("%s does not store attestations, so it cannot keep signatures", host)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "note: %s does not store attestations; pushing without signing\n", host)
		return false, nil
	}
	return true, nil
}

// signPushed signs the provenance of subject, and sbom when there is one,
// and uploads both attestations. A predicate this workflow already signed for
// subject is not signed again: pushing the same image or index under another
// tag (a version and latest) would otherwise pile up duplicate attestations.
func signPushed(ctx context.Context, out io.Writer, cl *client.Client, token, cdn string, ref naming.ImageReference, subject string, sbom []byte) error {
	gh, err := attest.GitHubFromEnv()
	if err != nil {
		return err
	}
	provenance, err := gh.Provenance()
	if err != nil {
		return err
	}
	predicates := []attest.Predicate{{Type: attest.ProvenanceType, Body: provenance}}
	if len(sbom) > 0 {
		predicates = append(predicates, attest.Predicate{Type: attest.SBOMType, Body: sbom})
	}
	workflow, _, _ := strings.Cut(gh.WorkflowRef, "@")
	listed, err := cl.Attestations(ctx, cdn, ref.Namespace, ref.Repository, subject)
	if err != nil {
		fmt.Fprintf(out, "note: could not list the attestations %s already has, signing anyway: %v\n", subject, err)
	}
	predicates = unsigned(predicates, listed, workflow)
	if len(predicates) == 0 {
		fmt.Fprintf(out, "Already signed %s by %s\n", subject, workflow)
		return nil
	}
	trust, err := attest.LoadTrust(ctx, sigstoreCacheDir())
	if err != nil {
		return err
	}
	signer := attest.Sigstore{Trust: trust, IDToken: func(ctx context.Context) (string, error) {
		return cl.ActionsIDToken(ctx, attest.SigstoreAudience)
	}}
	published, err := attest.Publish(ctx, cl, token, ref, subject, predicates, signer)
	if err != nil {
		return err
	}
	names := make([]string, len(published))
	for i, p := range published {
		names[i] = predicateName(p.PredicateType)
	}
	fmt.Fprintf(out, "Signed %s: %s, as %s\n", subject, strings.Join(names, " and "), gh.ServerURL+"/"+gh.WorkflowRef)
	return nil
}

// unsigned returns the predicates that have no attestation listed from
// workflow, the identity the registry records for a trusted publisher.
func unsigned(predicates []attest.Predicate, listed []client.AttestationRef, workflow string) []attest.Predicate {
	var out []attest.Predicate
	for _, p := range predicates {
		signed := false
		for _, a := range listed {
			if a.PredicateType == p.Type && a.Identity == workflow {
				signed = true
				break
			}
		}
		if !signed {
			out = append(out, p)
		}
	}
	return out
}

// signingStore is where this client keeps the policy, the remembered
// signers and the Sigstore cache; the daemon checks pulls from the same one.
// A variable so tests can verify against a private Sigstore instance.
var signingStore = func() attest.Store {
	return attest.Store{Policy: policyPath(), Signers: signersPath(), SigstoreCache: sigstoreCacheDir()}
}

// verificationFor returns the checks ref must pass (see
// attest.Store.PullVerifications): --identity adds to the policy's rule and
// the remembered signer, never replaces them.
func verificationFor(ref naming.ImageReference, identity string, verify bool) ([]attest.Verification, error) {
	return signingStore().PullVerifications(ref, identity, verify)
}

// verifySubject checks the signatures of subject against every check (see
// attest.Store.VerifySubject), and says on out when it starts remembering a
// signer. The results are those of the first check that found signatures.
func verifySubject(ctx context.Context, out io.Writer, ref naming.ImageReference, subject string, checks []attest.Verification) ([]attest.Result, error) {
	var first []attest.Result
	for _, v := range checks {
		results, remembered, err := signingStore().VerifySubject(ctx, ref, subject, v)
		if err != nil {
			return nil, err
		}
		if remembered != nil {
			fmt.Fprintf(out, "Remembering %s as the signer of %s: later pulls require it\n", termField(fmt.Sprint(*remembered)), attest.SubjectName(ref))
		}
		if first == nil {
			first = results
		}
	}
	return first, nil
}

// printVerified describes the attestations that verified.
func printVerified(out io.Writer, subject string, results []attest.Result) {
	fmt.Fprintf(out, "Verified %s\n", subject)
	for _, r := range results {
		fmt.Fprintf(out, "  %-10s signed by %s\n", termField(predicateName(r.PredicateType)), termField(fmt.Sprint(r.Signer)))
		if r.Commit != "" || r.Run != "" {
			fmt.Fprintf(out, "  %-10s commit %s, run %s\n", "", termField(r.Commit), termField(r.Run))
		}
	}
}

// verifiedAttestation is one verified attestation in registry verify's JSON.
type verifiedAttestation struct {
	Predicate     string `json:"predicate"`
	PredicateType string `json:"predicate_type"`
	Signer        string `json:"signer"`
	Commit        string `json:"commit,omitempty"`
	Ref           string `json:"ref,omitempty"`
	Run           string `json:"run,omitempty"`
}

// verifiedJSON is what registry verify --output json prints: the subject
// digest and the attestations that verified, as printVerified lists them.
func verifiedJSON(subject string, results []attest.Result) any {
	out := struct {
		Subject      string                `json:"subject"`
		Attestations []verifiedAttestation `json:"attestations"`
	}{Subject: subject, Attestations: []verifiedAttestation{}}
	for _, r := range results {
		out.Attestations = append(out.Attestations, verifiedAttestation{
			Predicate: predicateName(r.PredicateType), PredicateType: r.PredicateType,
			Signer: fmt.Sprint(r.Signer), Commit: r.Commit, Ref: r.Ref, Run: r.Run,
		})
	}
	return out
}

func newRegistryVerifyCmd() *cobra.Command {
	var identity, platform string
	cmd := &cobra.Command{
		Use:   "verify <[registry/]namespace/repository[:tag|@digest]>",
		Short: "Check an image's Sigstore signatures, as a pull does",
		Long: `Check an image's Sigstore signatures, as a pull does, without pulling it.

The signer it must have is the rule of the policy file
(~/.jerboa/policy.json) for the image's namespace, else the signer a pull
remembered for the repository (~/.jerboa/signers.json), else the workflow the
registry recorded as the uploader of each signature: a trusted publisher of
the namespace. --identity adds a signer it must also have; it never replaces
a rule or a remembered signer. An identity is a GitHub repository, optionally narrowed to one
workflow and one ref:

  owner/repo
  owner/repo/.github/workflows/publish.yml
  owner/repo/.github/workflows/publish.yml@refs/heads/main

A tag published for several platforms is checked for this host's platform,
or the one --platform names.`,
		Example: `  jerboa registry verify acme/web:v1
  jerboa registry verify acme/web:v1 --identity acme/web/.github/workflows/release.yml@refs/heads/main`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := naming.ParseImageReference(args[0])
			if err != nil {
				return fmt.Errorf("verify: %w", err)
			}
			v, err := verificationFor(ref, identity, true)
			if err != nil {
				return fmt.Errorf("verify: %w", err)
			}
			// Checking remembers nothing: only pulls do.
			for i := range v {
				v[i].Remember = false
			}
			subject, err := resolveSubject(cmd.Context(), ref, platform)
			if err != nil {
				return fmt.Errorf("verify: %w", err)
			}
			asJSON := false
			if format, _ := cmd.Flags().GetString("output"); format == "json" {
				asJSON = true
			}
			notes := cmd.OutOrStdout()
			if asJSON {
				notes = cmd.ErrOrStderr()
			}
			results, err := verifySubject(cmd.Context(), notes, ref, subject, v)
			if err != nil {
				return fmt.Errorf("verify: %w", err)
			}
			if asJSON {
				return printJSON(cmd.OutOrStdout(), verifiedJSON(subject, results))
			}
			printVerified(cmd.OutOrStdout(), subject, results)
			return nil
		},
	}
	cmd.Flags().StringVar(&identity, "identity", "", "the GitHub repository, workflow and ref the image must be signed from")
	cmd.Flags().StringVar(&platform, "platform", "", "the platform to check, for a tag published for several (default: this host's)")
	return cmd
}

func newRegistrySignersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signers",
		Short: "List the signers pulls remember for repositories",
		Long: `List the signers pulls remember for repositories.

The first pull of a signed image remembers the workflow that signed it, and
later pulls of the repository require that workflow, so a change of
publisher, or an unsigned image, is refused (~/.jerboa/signers.json).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			signers, err := attest.LoadSigners(signersPath())
			if err != nil {
				return err
			}
			list := signers.List()
			if format, _ := cmd.Flags().GetString("output"); format == "json" {
				type row struct {
					Repository string `json:"repository"`
					Signer     string `json:"signer"`
				}
				rows := make([]row, 0, len(list))
				for _, e := range list {
					rows = append(rows, row{Repository: e[0], Signer: e[1]})
				}
				return printJSON(cmd.OutOrStdout(), rows)
			}
			if len(list) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No signers remembered yet.")
				return nil
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "REPOSITORY\tSIGNER")
			for _, e := range list {
				fmt.Fprintf(w, "%s\t%s\n", termField(e[0]), termField(e[1]))
			}
			return w.Flush()
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "forget <[registry/]namespace/repository>",
		Short: "Forget a repository's signer, so the next pull trusts whoever signs it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := naming.ParseImageReference(args[0])
			if err != nil {
				return fmt.Errorf("signers forget: %w", err)
			}
			signers, err := attest.LoadSigners(signersPath())
			if err != nil {
				return err
			}
			key := attest.SignerKey(ref)
			ok, err := signers.Forget(key)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("signers forget: no signer remembered for %s", key)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Forgot the signer of %s\n", key)
			return nil
		},
	})
	return cmd
}

// resolveSubject returns the recipe ref names (see attest.ResolveSubject).
func resolveSubject(ctx context.Context, ref naming.ImageReference, platform string) (string, error) {
	return attest.ResolveSubject(ctx, ref, platform)
}
