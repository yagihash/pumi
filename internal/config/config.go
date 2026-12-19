// Package config reads pumi's configuration file (JSON).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Config is the whole configuration of one pumi process.
type Config struct {
	GitHubApp GitHubApp `json:"github_app"`
	Incus     Incus     `json:"incus"`
	Runner    Runner    `json:"runner"`
	// MaxRunners caps the runner containers of all targets together (idle and busy). It is what the Runner VM can hold.
	MaxRunners int      `json:"max_runners"`
	Targets    []Target `json:"targets"`
	// StateDir keeps one file per runner that pumi started, so that runners left behind by a crash or a reboot of the host are
	// removed (container and GitHub registration) at the next start. systemd's StateDirectory= sets $STATE_DIRECTORY.
	StateDir string `json:"state_dir"`
}

// GitHubApp is the App that registers the runners. It needs Administration (read and write) and Metadata (read) on the
// repositories of the targets, and must be installed on them.
type GitHubApp struct {
	ClientID       string `json:"client_id"`
	InstallationID int64  `json:"installation_id"`
	// PrivateKeyCredential is the name of a systemd credential (LoadCredentialEncrypted=) that holds the PEM key. It is read
	// from $CREDENTIALS_DIRECTORY/<name>.
	PrivateKeyCredential string `json:"private_key_credential"`
	// PrivateKeyFile is a path to the PEM key, for a run outside systemd (testing). Exactly one of the two must be set.
	PrivateKeyFile string `json:"private_key_file"`
}

// Incus says where the runner containers live: podman inside an Incus VM, reached with `incus exec` (vsock, not the network).
type Incus struct {
	// Instance is the name of the Runner VM.
	Instance string `json:"instance"`
	// Command is the incus CLI. Default "incus".
	Command string `json:"command"`
}

// Runner is how each runner container is started.
type Runner struct {
	// Image is the OCI image of the runner. Default ghcr.io/actions/actions-runner:latest. The scale sets disable the runner's
	// self-update, and GitHub refuses runners that are too old, so pumi pulls this image again every ImageRefreshHours.
	Image             string   `json:"image"`
	ImageRefreshHours int      `json:"image_refresh_hours"`
	Memory            string   `json:"memory"`     // podman --memory, e.g. "2g"
	CPUs              string   `json:"cpus"`       // podman --cpus, e.g. "1"
	PidsLimit         int      `json:"pids_limit"` // podman --pids-limit
	ExtraPodmanArgs   []string `json:"extra_podman_args"`
}

// Target is one runner scale set: the runners of one repository.
type Target struct {
	// Repository is "owner/name". The runners can run the jobs of this repository only.
	Repository string `json:"repository"`
	// ScaleSet is the name of the scale set; workflows select it with `runs-on: <ScaleSet>`.
	ScaleSet string `json:"scale_set"`
	// Labels are extra labels of the scale set (the name is always one).
	Labels []string `json:"labels"`
	// MinIdle is how many runners wait for jobs when there are none.
	MinIdle int `json:"min_idle"`
	// MaxRunners caps the runners of this target (idle and busy).
	MaxRunners int `json:"max_runners"`
}

// GitHubConfigURL is the URL that scaleset.Client takes for a repository-level scale set.
func (t Target) GitHubConfigURL() string { return "https://github.com/" + t.Repository }

var (
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	scaleSetRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
)

// Load reads and validates the file at path. Unknown fields are an error, so that a typo is not silently ignored.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes and validates a configuration.
func Parse(b []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if dec.More() {
		return nil, errors.New("decode config: trailing data after the JSON object")
	}
	c.defaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) defaults() {
	if c.Incus.Command == "" {
		c.Incus.Command = "incus"
	}
	if c.Runner.Image == "" {
		c.Runner.Image = "ghcr.io/actions/actions-runner:latest"
	}
	if c.Runner.ImageRefreshHours == 0 {
		c.Runner.ImageRefreshHours = 24
	}
	if c.Runner.PidsLimit == 0 {
		c.Runner.PidsLimit = 4096
	}
	if c.StateDir == "" {
		if d := os.Getenv("STATE_DIRECTORY"); d != "" {
			// systemd may give several, separated by colons; the first is ours.
			c.StateDir = strings.SplitN(d, ":", 2)[0]
		} else {
			c.StateDir = "/var/lib/pumi"
		}
	}
}

// Validate checks the configuration. It reports every problem, not only the first.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if c.GitHubApp.ClientID == "" {
		add("github_app.client_id is required")
	}
	if c.GitHubApp.InstallationID <= 0 {
		add("github_app.installation_id is required")
	}
	if (c.GitHubApp.PrivateKeyCredential == "") == (c.GitHubApp.PrivateKeyFile == "") {
		add("exactly one of github_app.private_key_credential and github_app.private_key_file must be set")
	}
	if n := c.GitHubApp.PrivateKeyCredential; n != "" && (strings.ContainsAny(n, "/\x00") || n == "." || n == "..") {
		add("github_app.private_key_credential must be a credential name, not a path: %q", n)
	}
	if c.Incus.Instance == "" {
		add("incus.instance is required")
	}
	if c.Runner.ImageRefreshHours < 0 {
		add("runner.image_refresh_hours must not be negative")
	}
	if c.Runner.PidsLimit < 0 {
		add("runner.pids_limit must not be negative")
	}
	for _, a := range c.Runner.ExtraPodmanArgs {
		if !strings.HasPrefix(a, "-") {
			// Positional arguments would be taken as the image or the command; only options belong here.
			add("runner.extra_podman_args must hold options only (each starting with '-'): %q", a)
		}
	}
	if c.MaxRunners <= 0 {
		add("max_runners must be at least 1")
	}
	if !filepath.IsAbs(c.StateDir) {
		add("state_dir must be an absolute path: %q", c.StateDir)
	}
	if len(c.Targets) == 0 {
		add("at least one target is required")
	}
	for i, t := range c.Targets {
		p := fmt.Sprintf("targets[%d]", i)
		if !repoRe.MatchString(t.Repository) {
			add("%s.repository must be owner/name: %q", p, t.Repository)
		}
		if !scaleSetRe.MatchString(t.ScaleSet) {
			add("%s.scale_set must be lower-case letters, digits and '-', at most 40: %q", p, t.ScaleSet)
		}
		if t.MaxRunners <= 0 {
			add("%s.max_runners must be at least 1", p)
		}
		if t.MinIdle < 0 || t.MinIdle > t.MaxRunners {
			add("%s.min_idle must be between 0 and max_runners", p)
		}
		for _, l := range t.Labels {
			if l == "" || strings.ContainsAny(l, ", \t\n") {
				add("%s.labels has an invalid label: %q", p, l)
			}
		}
	}
	// The idle runners of every target must fit under the shared cap at once, or some targets never get theirs.
	sumIdle := 0
	for _, t := range c.Targets {
		sumIdle += t.MinIdle
	}
	if c.MaxRunners > 0 && sumIdle > c.MaxRunners {
		add("the min_idle of all targets add up to %d, over max_runners %d", sumIdle, c.MaxRunners)
	}
	// Scale set names must be unique across targets too: they name the containers and the runners.
	names := map[string]bool{}
	for i, t := range c.Targets {
		if names[t.ScaleSet] {
			add("targets[%d].scale_set %q is used by another target; use a different name per target", i, t.ScaleSet)
		}
		names[t.ScaleSet] = true
	}
	return errors.Join(errs...)
}

// PrivateKey reads the PEM key of the App, from the systemd credential or from the file.
func (c *Config) PrivateKey() (string, error) {
	path := c.GitHubApp.PrivateKeyFile
	if n := c.GitHubApp.PrivateKeyCredential; n != "" {
		dir := os.Getenv("CREDENTIALS_DIRECTORY")
		if dir == "" {
			return "", fmt.Errorf("credential %q: $CREDENTIALS_DIRECTORY is not set (run under systemd with LoadCredentialEncrypted=)", n)
		}
		path = filepath.Join(dir, n)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the App's private key: %w", err)
	}
	if !bytes.Contains(b, []byte("PRIVATE KEY-----")) {
		return "", errors.New("the App's private key is not in PEM format")
	}
	return string(b), nil
}
