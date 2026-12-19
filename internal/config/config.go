package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Config struct {
	GitHubApp   GitHubApp   `json:"github_app"`
	Incus       Incus       `json:"incus"`
	Runner      Runner      `json:"runner"`
	MaxRunners  int         `json:"max_runners"`
	Targets     []Target    `json:"targets"`
	AutoTargets AutoTargets `json:"auto_targets"`
	StateDir    string      `json:"state_dir"`
	// DrainTimeoutSeconds is how long pumi, told to stop (SIGTERM), waits for the jobs that are running to finish before it
	// stops their runners. TimeoutStopSec of the unit must leave time beyond it to remove the runners.
	DrainTimeoutSeconds int `json:"drain_timeout_seconds"`
}

const (
	// DefaultDrainTimeoutSeconds fits in TimeoutStopSec=180s of deploy/pumi.service with the time to remove the runners.
	DefaultDrainTimeoutSeconds = 120
	maxDrainTimeoutSeconds     = 3600
)

// AutoTargets makes a target of every repository the App is installed on.
type AutoTargets struct {
	Enabled        bool     `json:"enabled"`
	ScaleSet       string   `json:"scale_set"`
	Labels         []string `json:"labels"`
	MinIdle        int      `json:"min_idle"`
	MaxRunners     int      `json:"max_runners"`
	Exclude        []string `json:"exclude"`
	RefreshMinutes int      `json:"refresh_minutes"`
}

const DefaultAutoScaleSet = "pumi-small"

// Target returns the target that a repository gets from a.
func (a AutoTargets) Target(repository string) Target {
	return Target{Repository: repository, ScaleSet: a.ScaleSet, Labels: a.Labels, MinIdle: a.MinIdle, MaxRunners: a.MaxRunners}
}

// Excluded reports whether repository is in a.Exclude (compared without regard to case).
func (a AutoTargets) Excluded(repository string) bool {
	for _, e := range a.Exclude {
		if strings.EqualFold(e, repository) {
			return true
		}
	}
	return false
}

type GitHubApp struct {
	ClientID             string `json:"client_id"`
	InstallationID       int64  `json:"installation_id"`
	PrivateKeyCredential string `json:"private_key_credential"`
	PrivateKeyFile       string `json:"private_key_file"`
}

type Incus struct {
	Instance string `json:"instance"`
	Command  string `json:"command"`
}

type Runner struct {
	Image             string   `json:"image"`
	ImageRefreshHours int      `json:"image_refresh_hours"`
	Memory            string   `json:"memory"`
	CPUs              string   `json:"cpus"`
	PidsLimit         int      `json:"pids_limit"`
	ExtraPodmanArgs   []string `json:"extra_podman_args"`
	// ExitTimeoutSeconds is how long pumi waits, after a job completed, for its runner to exit by itself before it
	// stops the container by force.
	ExitTimeoutSeconds int `json:"exit_timeout_seconds"`
	// Verify, when set, makes pumi verify the build provenance of the image it pulls, and start runners only from a
	// digest it verified.
	Verify *Verify `json:"verify,omitempty"`
}

// Verify is how pumi checks the build provenance (GitHub artifact attestation) of the runner image, with
// gh attestation verify.
type Verify struct {
	// Repository is the owner/name of the repository whose workflow built the image (--repo).
	Repository string `json:"repository"`
	// SignerWorkflow is the workflow that signed the attestation, as owner/name/.github/workflows/<file>
	// (--signer-workflow).
	SignerWorkflow string `json:"signer_workflow"`
	// SourceRef, if set, is the Git ref the image was built from, such as refs/heads/main (--source-ref).
	SourceRef string `json:"source_ref"`
	// Command is the gh command; "gh" (looked up in $PATH) by default.
	Command string `json:"command"`
}

const (
	DefaultExitTimeoutSeconds = 60
	maxExitTimeoutSeconds     = 3600
)

type Target struct {
	Repository string   `json:"repository"`
	ScaleSet   string   `json:"scale_set"`
	Labels     []string `json:"labels"`
	MinIdle    int      `json:"min_idle"`
	MaxRunners int      `json:"max_runners"`
}

func (t Target) GitHubConfigURL() string { return "https://github.com/" + t.Repository }

func (t Target) ID() string {
	sum := sha256.Sum256([]byte(t.key()))
	return hex.EncodeToString(sum[:4])
}

func (t Target) key() string { return strings.ToLower(t.Repository) + "/" + t.ScaleSet }

var (
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	workflowRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}/\.github/workflows/[A-Za-z0-9._-]+\.ya?ml$`)
	refRe      = regexp.MustCompile(`^refs/(?:heads|tags)/[A-Za-z0-9._/-]+$`)
	scaleSetRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
)

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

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
	if c.Runner.ExitTimeoutSeconds == 0 {
		c.Runner.ExitTimeoutSeconds = DefaultExitTimeoutSeconds
	}
	if c.DrainTimeoutSeconds == 0 {
		c.DrainTimeoutSeconds = DefaultDrainTimeoutSeconds
	}
	if v := c.Runner.Verify; v != nil && v.Command == "" {
		v.Command = "gh"
	}
	if c.AutoTargets.Enabled {
		if c.AutoTargets.ScaleSet == "" {
			c.AutoTargets.ScaleSet = DefaultAutoScaleSet
		}
		if c.AutoTargets.RefreshMinutes == 0 {
			c.AutoTargets.RefreshMinutes = 10
		}
	}
	if c.StateDir == "" {
		if d := os.Getenv("STATE_DIRECTORY"); d != "" {
			c.StateDir = strings.SplitN(d, ":", 2)[0]
		} else {
			c.StateDir = "/var/lib/pumi"
		}
	}
}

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
	if n := c.Runner.ExitTimeoutSeconds; n < 1 || n > maxExitTimeoutSeconds {
		add("runner.exit_timeout_seconds must be between 1 and %d", maxExitTimeoutSeconds)
	}
	if v := c.Runner.Verify; v != nil {
		if !repoRe.MatchString(v.Repository) {
			add("runner.verify.repository must be owner/name: %q", v.Repository)
		}
		if !workflowRe.MatchString(v.SignerWorkflow) {
			add("runner.verify.signer_workflow must be owner/name/.github/workflows/<file>.yml: %q", v.SignerWorkflow)
		}
		if v.SourceRef != "" && (!refRe.MatchString(v.SourceRef) || strings.Contains(v.SourceRef, "..")) {
			add("runner.verify.source_ref must be refs/heads/<branch> or refs/tags/<tag>: %q", v.SourceRef)
		}
		if strings.HasPrefix(v.Command, "-") {
			add("runner.verify.command must not start with '-': %q", v.Command)
		}
		if !qualifiedImage(c.Runner.Image) {
			add("runner.image must name its registry (such as ghcr.io/owner/name:tag) when runner.verify is set: %q", c.Runner.Image)
		}
	}
	for _, a := range c.Runner.ExtraPodmanArgs {
		if !strings.HasPrefix(a, "-") {
			add("runner.extra_podman_args must hold options only (each starting with '-'): %q", a)
		}
	}
	if c.MaxRunners <= 0 {
		add("max_runners must be at least 1")
	}
	if n := c.DrainTimeoutSeconds; n < 1 || n > maxDrainTimeoutSeconds {
		add("drain_timeout_seconds must be between 1 and %d", maxDrainTimeoutSeconds)
	}
	if !filepath.IsAbs(c.StateDir) {
		add("state_dir must be an absolute path: %q", c.StateDir)
	}
	if len(c.Targets) == 0 && !c.AutoTargets.Enabled {
		add("at least one target is required (or auto_targets.enabled)")
	}
	for i, t := range c.Targets {
		p := fmt.Sprintf("targets[%d]", i)
		if !repoRe.MatchString(t.Repository) {
			add("%s.repository must be owner/name: %q", p, t.Repository)
		}
		validateScaling(add, p, t.ScaleSet, t.Labels, t.MinIdle, t.MaxRunners)
	}
	sumIdle := 0
	for _, t := range c.Targets {
		sumIdle += t.MinIdle
	}
	if c.MaxRunners > 0 && sumIdle > c.MaxRunners {
		add("the min_idle of all targets add up to %d, over max_runners %d", sumIdle, c.MaxRunners)
	}
	if a := c.AutoTargets; a.Enabled {
		validateScaling(add, "auto_targets", a.ScaleSet, a.Labels, a.MinIdle, a.MaxRunners)
		if a.RefreshMinutes < 1 {
			add("auto_targets.refresh_minutes must be at least 1")
		}
		for i, e := range a.Exclude {
			if !repoRe.MatchString(e) {
				add("auto_targets.exclude[%d] must be owner/name: %q", i, e)
			}
		}
		// The min_idle of the automatic targets is not checked against max_runners for all of them: their number is
		// not known here. One of them must fit next to the targets; pumi warns when more do not.
		if c.MaxRunners > 0 && a.MinIdle > 0 && sumIdle+a.MinIdle > c.MaxRunners {
			add("the min_idle of all targets and of auto_targets add up to %d, over max_runners %d", sumIdle+a.MinIdle, c.MaxRunners)
		}
	} else if a.ScaleSet != "" || len(a.Labels) > 0 || a.MinIdle != 0 || a.MaxRunners != 0 || len(a.Exclude) > 0 || a.RefreshMinutes != 0 {
		add("auto_targets has settings but is not enabled; set auto_targets.enabled to true, or remove auto_targets")
	}
	keys := map[string]int{}
	ids := map[string]int{}
	for i, t := range c.Targets {
		if j, ok := keys[t.key()]; ok {
			add("targets[%d] has the same repository and scale_set as targets[%d] (%s %q); use a different scale_set within a repository", i, j, t.Repository, t.ScaleSet)
			continue
		}
		keys[t.key()] = i
		if j, ok := ids[t.ID()]; ok {
			add("targets[%d] and targets[%d] get the same ID %s; use a different scale_set", i, j, t.ID())
		}
		ids[t.ID()] = i
	}
	return errors.Join(errs...)
}

func validateScaling(add func(string, ...any), p, scaleSet string, labels []string, minIdle, maxRunners int) {
	if !scaleSetRe.MatchString(scaleSet) {
		add("%s.scale_set must be lower-case letters, digits and '-', at most 40: %q", p, scaleSet)
	}
	if maxRunners <= 0 {
		add("%s.max_runners must be at least 1", p)
	}
	if minIdle < 0 || minIdle > maxRunners {
		add("%s.min_idle must be between 0 and max_runners", p)
	}
	for _, l := range labels {
		if l == "" || strings.ContainsAny(l, ", \t\n") {
			add("%s.labels has an invalid label: %q", p, l)
		}
	}
}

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

// qualifiedImage reports whether image starts with a registry: a host name with a dot or a port, or localhost.
func qualifiedImage(image string) bool {
	host, rest, ok := strings.Cut(image, "/")
	if !ok || rest == "" || strings.ContainsAny(image, " \t\n") || strings.HasPrefix(image, "-") {
		return false
	}
	return strings.ContainsAny(host, ".:") || host == "localhost"
}

// ValidRepository reports whether s is an owner/name a target may use.
func ValidRepository(s string) bool { return repoRe.MatchString(s) }

// ValidScaleSet reports whether s is a scale set name a target may use.
func ValidScaleSet(s string) bool { return scaleSetRe.MatchString(s) }

// HasTarget reports whether a target of c uses the scale set name of repository.
func (c *Config) HasTarget(repository, scaleSet string) bool {
	for _, t := range c.Targets {
		if strings.EqualFold(t.Repository, repository) && t.ScaleSet == scaleSet {
			return true
		}
	}
	return false
}
