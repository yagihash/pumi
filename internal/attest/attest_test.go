package attest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const ref = "ghcr.io/yagihash/pumi-runner@sha256:6fbd04cd4c5cb9e4f24e5854409364bd0da0f5f123ab76c2514a43e664b2181e"

var policy = Policy{
	Repository:     "yagihash/pumi",
	SignerWorkflow: "yagihash/pumi/.github/workflows/runner-image.yml",
	SourceRef:      "refs/heads/main",
}

// verifiedJSON is the output of gh attestation verify --format json for ref, an image runner-image.yml built.
func verifiedJSON(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "verified.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type ghCall struct {
	env  []string
	name string
	args []string
}

func fakeGH(t *testing.T, out []byte, runErr error) (*GH, *[]ghCall) {
	var calls []ghCall
	g := &GH{
		Command: "/usr/bin/gh",
		Dir:     filepath.Join(t.TempDir(), "gh"),
		Policy:  policy,
		Token:   func(context.Context) (string, error) { return "ghs_token", nil },
		run: func(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
			calls = append(calls, ghCall{env: env, name: name, args: args})
			return out, runErr
		},
	}
	return g, &calls
}

func TestVerify(t *testing.T) {
	g, calls := fakeGH(t, verifiedJSON(t), nil)
	res, err := g.Verify(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if res.SignerWorkflow != "https://github.com/yagihash/pumi/.github/workflows/runner-image.yml@refs/heads/main" ||
		res.SourceRef != "refs/heads/main" || res.SourceDigest != "923a19b59910551f8963a4a1a5f0011a9428c81a" ||
		!strings.Contains(res.RunID, "/actions/runs/50532418447/") {
		t.Fatalf("result = %+v", res)
	}
	c := (*calls)[0]
	want := []string{
		"attestation", "verify", "oci://" + ref, "--bundle-from-oci",
		"--repo", "yagihash/pumi",
		"--signer-workflow", "yagihash/pumi/.github/workflows/runner-image.yml",
		"--deny-self-hosted-runners", "--format", "json",
		"--source-ref", "refs/heads/main",
	}
	if c.name != "/usr/bin/gh" || !slices.Equal(c.args, want) {
		t.Fatalf("command = %s %q", c.name, c.args)
	}
	for _, e := range []string{"GH_TOKEN=ghs_token", "GH_CONFIG_DIR=" + filepath.Join(g.Dir, "config"), "XDG_CACHE_HOME=" + filepath.Join(g.Dir, "cache"), "HOME=" + filepath.Join(g.Dir, "home")} {
		if !slices.Contains(c.env, e) {
			t.Errorf("env lacks %q: %q", e, c.env)
		}
	}
	if fi, err := os.Stat(g.Dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir: %v %v", fi, err)
	}
}

func TestVerifyWithoutSourceRef(t *testing.T) {
	g, calls := fakeGH(t, verifiedJSON(t), nil)
	g.Policy.SourceRef = ""
	if _, err := g.Verify(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if slices.Contains((*calls)[0].args, "--source-ref") {
		t.Fatalf("args = %q", (*calls)[0].args)
	}
}

func TestVerifyFails(t *testing.T) {
	g, _ := fakeGH(t, nil, errors.New("exit status 1: no matching attestations"))
	if _, err := g.Verify(context.Background(), ref); err == nil || !strings.Contains(err.Error(), "no matching") {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyRejectsRefWithoutDigest(t *testing.T) {
	for _, r := range []string{"ghcr.io/yagihash/pumi-runner:latest", "ghcr.io/yagihash/pumi-runner@sha256:abc", "-x@sha256:" + strings.Repeat("a", 64), ""} {
		g, calls := fakeGH(t, verifiedJSON(t), nil)
		if _, err := g.Verify(context.Background(), r); err == nil {
			t.Errorf("Verify accepted %q", r)
		}
		if len(*calls) != 0 {
			t.Errorf("gh ran for %q", r)
		}
	}
}

func TestVerifyTokenError(t *testing.T) {
	g, calls := fakeGH(t, verifiedJSON(t), nil)
	g.Token = func(context.Context) (string, error) { return "", errors.New("no token") }
	if _, err := g.Verify(context.Background(), ref); err == nil {
		t.Fatal("no error")
	}
	if len(*calls) != 0 {
		t.Fatal("gh ran without a token")
	}
}

// parse checks the policy again on what gh reports.
func TestParseChecksPolicy(t *testing.T) {
	out := verifiedJSON(t)
	digest := ref[strings.LastIndex(ref, ":")+1:]
	if _, err := parse(out, policy, digest); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		p   Policy
		out string
	}{
		"other repository": {p: Policy{Repository: "yagihash/other", SignerWorkflow: policy.SignerWorkflow}},
		"other workflow":   {p: Policy{Repository: policy.Repository, SignerWorkflow: "yagihash/pumi/.github/workflows/release.yml"}},
		"workflow prefix":  {p: Policy{Repository: policy.Repository, SignerWorkflow: "yagihash/pumi/.github/workflows/runner-image.y"}},
		"other ref":        {p: Policy{Repository: policy.Repository, SignerWorkflow: policy.SignerWorkflow, SourceRef: "refs/heads/dev"}},
		"self-hosted":      {p: policy, out: strings.ReplaceAll(string(out), `"github-hosted"`, `"self-hosted"`)},
		"empty":            {p: policy, out: "[]"},
		"other subject":    {p: policy, out: strings.ReplaceAll(string(out), digest, strings.Repeat("0", 64))},
		"other predicate":  {p: policy, out: strings.ReplaceAll(string(out), `"predicateType":"https://slsa.dev/provenance/v1"`, `"predicateType":"https://in-toto.io/attestation/release/v0.1"`)},
		"not json":         {p: policy, out: "Loaded digest"},
	}
	for name, c := range cases {
		o := out
		if c.out != "" {
			o = []byte(c.out)
		}
		if _, err := parse(o, c.p, digest); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
