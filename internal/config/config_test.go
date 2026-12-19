package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const valid = `{
  "github_app": {"client_id": "Iv23abc", "installation_id": 1, "private_key_credential": "github-app-key"},
  "incus": {"instance": "pumi-runner"},
  "max_runners": 4,
  "state_dir": "/var/lib/pumi",
  "targets": [
    {"repository": "yagihash/rivus", "scale_set": "tuna-rivus", "min_idle": 1, "max_runners": 2},
    {"repository": "yagihash/rivus-bench", "scale_set": "tuna-rivus-bench", "max_runners": 3}
  ]
}`

func TestParseValid(t *testing.T) {
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.Incus.Command != "incus" || c.Runner.Image != "ghcr.io/actions/actions-runner:latest" || c.Runner.PidsLimit != 4096 || c.Runner.ImageRefreshHours != 24 {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if got := c.Targets[0].GitHubConfigURL(); got != "https://github.com/yagihash/rivus" {
		t.Fatalf("GitHubConfigURL = %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"unknown field":   strings.Replace(valid, `"max_runners": 4`, `"max_runner": 4`, 1),
		"both keys":       strings.Replace(valid, `"private_key_credential": "github-app-key"`, `"private_key_credential": "k", "private_key_file": "/k"`, 1),
		"credential path": strings.Replace(valid, `"github-app-key"`, `"../key"`, 1),
		"min over max":    strings.Replace(valid, `"min_idle": 1, "max_runners": 2`, `"min_idle": 3, "max_runners": 2`, 1),
		"bad repo":        strings.Replace(valid, `yagihash/rivus"`, `yagihash"`, 1),
		"dup target":      strings.Replace(valid, `"yagihash/rivus-bench", "scale_set": "tuna-rivus-bench"`, `"yagihash/rivus", "scale_set": "tuna-rivus"`, 1),
		"dup target case": strings.Replace(valid, `"yagihash/rivus-bench", "scale_set": "tuna-rivus-bench"`, `"Yagihash/Rivus", "scale_set": "tuna-rivus"`, 1),
		"bad scale set":   strings.Replace(valid, `"tuna-rivus"`, `"Tuna Rivus"`, 1),
		"positional arg":  strings.Replace(valid, `"max_runners": 4`, `"max_runners": 4, "runner": {"extra_podman_args": ["sh"]}`, 1),
		"trailing data":   valid + "{}",
		"idle over cap":   strings.Replace(strings.Replace(valid, `"max_runners": 4`, `"max_runners": 2`, 1), `"max_runners": 3}`, `"min_idle": 2, "max_runners": 3}`, 1),
	}
	for name, in := range cases {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSameScaleSetInOtherRepositories(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(valid, `"tuna-rivus-bench"`, `"tuna-rivus"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	a, b := c.Targets[0], c.Targets[1]
	if a.ScaleSet != b.ScaleSet || a.ID() == b.ID() {
		t.Fatalf("IDs %s and %s for scale sets %q and %q", a.ID(), b.ID(), a.ScaleSet, b.ScaleSet)
	}
}

func TestTargetID(t *testing.T) {
	a := Target{Repository: "yagihash/rivus", ScaleSet: "tuna-gate"}
	b := Target{Repository: "YagiHash/Rivus", ScaleSet: "tuna-gate"}
	if a.ID() != b.ID() {
		t.Fatalf("the ID depends on the case of the repository: %s, %s", a.ID(), b.ID())
	}
	if got := a.ID(); len(got) != 8 || strings.Trim(got, "0123456789abcdef") != "" {
		t.Fatalf("ID = %q, want 8 lower-case hex digits", got)
	}
}

func TestExampleConfig(t *testing.T) {
	if _, err := Load("../../deploy/config.example.json"); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateKeyFromCredential(t *testing.T) {
	dir := t.TempDir()
	pem := "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----\n"
	if err := os.WriteFile(filepath.Join(dir, "github-app-key"), []byte(pem), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.PrivateKey()
	if err != nil || got != pem {
		t.Fatalf("PrivateKey = %q, %v", got, err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	if _, err := c.PrivateKey(); err == nil {
		t.Fatal("no error without $CREDENTIALS_DIRECTORY")
	}
}

func TestHasTarget(t *testing.T) {
	c := &Config{Targets: []Target{{Repository: "yagihash/pumi", ScaleSet: "tuna-test"}}}
	for _, tt := range []struct {
		repo, scaleSet string
		want           bool
	}{
		{"yagihash/pumi", "tuna-test", true},
		{"YAGIHASH/PUMI", "tuna-test", true},
		{"yagihash/pumi", "tuna", false},
		{"yagihash/rivus", "tuna-test", false},
	} {
		if got := c.HasTarget(tt.repo, tt.scaleSet); got != tt.want {
			t.Errorf("HasTarget(%q, %q) = %v, want %v", tt.repo, tt.scaleSet, got, tt.want)
		}
	}
}
