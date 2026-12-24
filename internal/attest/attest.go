// Package attest verifies the build provenance (GitHub artifact attestations) of container images with
// gh attestation verify.
package attest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/yagihash/pumi/internal/capture"
)

// Timeout bounds one run of gh attestation verify.
const Timeout = 3 * time.Minute

// GitHubHosted is the runner environment of a certificate from a build on a GitHub-hosted runner.
const GitHubHosted = "github-hosted"

// SLSAProvenance is the predicate type of the build provenance actions/attest makes.
const SLSAProvenance = "https://slsa.dev/provenance/v1"

// Policy is what an attestation must show.
type Policy struct {
	// Repository is owner/name of the repository whose workflow built the image.
	Repository string
	// SignerWorkflow is owner/name/.github/workflows/<file> of the workflow that signed the attestation.
	SignerWorkflow string
	// SourceRef, if set, is the Git ref the image was built from.
	SourceRef string
}

// Result is what a verified attestation tells about the build.
type Result struct {
	// SignerWorkflow is the URI of the workflow that signed the attestation, with its ref.
	SignerWorkflow string
	// SourceRef and SourceDigest are the Git ref and commit the image was built from.
	SourceRef    string
	SourceDigest string
	// RunID is the URI of the workflow run that built the image.
	RunID string
}

// GH verifies attestations with the gh command. gh keeps its configuration, state and the cache of Sigstore's TUF
// repositories under Dir, so that it runs where the home directory is out of reach (ProtectHome= of systemd).
type GH struct {
	Command string
	Dir     string
	Policy  Policy
	// Token returns a GitHub token for gh, which refuses to run without one. With --bundle-from-oci, gh reads the
	// attestations from the registry, so the token needs no permission.
	Token func(ctx context.Context) (string, error)

	run func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
}

var refRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(?::[0-9]+)?/[a-z0-9._/-]+@sha256:[0-9a-f]{64}$`)

// Args returns the arguments of gh attestation verify for the image ref (registry/repository@sha256:<hex>).
func (g *GH) Args(ref string) []string {
	a := []string{
		"attestation", "verify", "oci://" + ref,
		"--bundle-from-oci",
		"--repo", g.Policy.Repository,
		"--signer-workflow", g.Policy.SignerWorkflow,
		"--deny-self-hosted-runners",
		"--format", "json",
	}
	if g.Policy.SourceRef != "" {
		a = append(a, "--source-ref", g.Policy.SourceRef)
	}
	return a
}

// Verify verifies the build provenance of the image ref, which must name its digest
// (registry/repository@sha256:<hex>).
func (g *GH) Verify(ctx context.Context, ref string) (Result, error) {
	if !refRe.MatchString(ref) {
		return Result{}, fmt.Errorf("not an image reference with a digest: %q", ref)
	}
	if err := os.MkdirAll(g.Dir, 0o700); err != nil {
		return Result{}, fmt.Errorf("directory for gh: %w", err)
	}
	tok, err := g.Token(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("token for gh: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	run := g.run
	if run == nil {
		run = runCommand
	}
	out, err := run(ctx, g.env(tok), g.Command, g.Args(ref)...)
	if err != nil {
		return Result{}, err
	}
	return parse(out, g.Policy, ref[strings.LastIndex(ref, "@sha256:")+len("@sha256:"):])
}

// env is the environment of gh: only what it needs, so that nothing of pumi's environment changes how it verifies.
func (g *GH) env(token string) []string {
	env := []string{
		"GH_TOKEN=" + token,
		"HOME=" + filepath.Join(g.Dir, "home"),
		"GH_CONFIG_DIR=" + filepath.Join(g.Dir, "config"),
		"XDG_CONFIG_HOME=" + filepath.Join(g.Dir, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(g.Dir, "cache"),
		"XDG_STATE_HOME=" + filepath.Join(g.Dir, "state"),
		"XDG_DATA_HOME=" + filepath.Join(g.Dir, "data"),
		// No credentials of a registry: the image and its attestations are read anonymously.
		"DOCKER_CONFIG=" + filepath.Join(g.Dir, "docker"),
		"GH_NO_UPDATE_NOTIFIER=1",
		"GH_PROMPT_DISABLED=1",
		"GH_SPINNER_DISABLED=1",
		"GH_TELEMETRY=false",
		"NO_COLOR=1",
	}
	for _, k := range []string{"PATH", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// What pumi keeps of the output of gh: the attestations it verified, as JSON, of some tens of kilobytes each. They are
// made of what the registry sent.
const (
	maxStdout = 8 << 20
	maxStderr = 64 << 10
)

func runCommand(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Dir = "/"
	stdout, stderr, err := capture.Run(cmd, maxStdout, maxStderr)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > 2000 {
			msg = msg[:2000] + "..."
		}
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
	}
	return stdout, nil
}

type subject struct {
	Digest struct {
		SHA256 string `json:"sha256"`
	} `json:"digest"`
}

type verified []struct {
	VerificationResult struct {
		Statement struct {
			PredicateType string    `json:"predicateType"`
			Subject       []subject `json:"subject"`
		} `json:"statement"`
		Signature struct {
			Certificate struct {
				SourceRepositoryURI    string `json:"sourceRepositoryURI"`
				SourceRepositoryRef    string `json:"sourceRepositoryRef"`
				SourceRepositoryDigest string `json:"sourceRepositoryDigest"`
				BuildSignerURI         string `json:"buildSignerURI"`
				RunnerEnvironment      string `json:"runnerEnvironment"`
				RunInvocationURI       string `json:"runInvocationURI"`
			} `json:"certificate"`
		} `json:"signature"`
	} `json:"verificationResult"`
}

// parse reads the output of gh attestation verify --format json for the image of digest (hex, without sha256:). gh
// has checked the policy already; parse checks it again on what gh reports, so that a change of gh's flags or output
// does not let an image through unnoticed.
func parse(out []byte, p Policy, digest string) (Result, error) {
	var v verified
	if err := json.Unmarshal(out, &v); err != nil {
		return Result{}, fmt.Errorf("read the output of gh: %w", err)
	}
	if len(v) == 0 {
		return Result{}, errors.New("gh verified no attestation")
	}
	workflow := "https://github.com/" + p.SignerWorkflow + "@"
	var errs []error
	for _, a := range v {
		c := a.VerificationResult.Signature.Certificate
		st := a.VerificationResult.Statement
		switch {
		case st.PredicateType != SLSAProvenance:
			errs = append(errs, fmt.Errorf("predicate %q, not %s", st.PredicateType, SLSAProvenance))
		case !slices.ContainsFunc(st.Subject, func(s subject) bool { return s.Digest.SHA256 == digest }):
			errs = append(errs, fmt.Errorf("the attestation is not about sha256:%s", digest))
		case !strings.EqualFold(c.SourceRepositoryURI, "https://github.com/"+p.Repository):
			errs = append(errs, fmt.Errorf("built in %q, not %s", c.SourceRepositoryURI, p.Repository))
		case !strings.HasPrefix(strings.ToLower(c.BuildSignerURI), strings.ToLower(workflow)):
			errs = append(errs, fmt.Errorf("signed by %q, not %s", c.BuildSignerURI, p.SignerWorkflow))
		case c.RunnerEnvironment != GitHubHosted:
			errs = append(errs, fmt.Errorf("built on a runner %q, not %s", c.RunnerEnvironment, GitHubHosted))
		case p.SourceRef != "" && c.SourceRepositoryRef != p.SourceRef:
			errs = append(errs, fmt.Errorf("built from %q, not %s", c.SourceRepositoryRef, p.SourceRef))
		default:
			return Result{SignerWorkflow: c.BuildSignerURI, SourceRef: c.SourceRepositoryRef, SourceDigest: c.SourceRepositoryDigest, RunID: c.RunInvocationURI}, nil
		}
	}
	return Result{}, fmt.Errorf("no attestation gh verified matches the policy: %w", errors.Join(errs...))
}
