package podman

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yagihash/pumi/internal/capture"
)

const (
	LabelManaged    = "pumi.managed"
	LabelTarget     = "pumi.target"
	LabelScaleSet   = "pumi.scale_set"
	LabelRepository = "pumi.repository"

	jitEnv = "ACTIONS_RUNNER_INPUT_JITCONFIG"
)

type Runtime struct {
	incus    string
	instance string
	run      func(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error)
}

func New(incusCmd, instance string) *Runtime {
	return &Runtime{incus: incusCmd, instance: instance, run: runCommand}
}

// What pumi keeps of the output of a command in the Runner VM. The longest it reads is the list of the runners'
// containers, of some 60 bytes each; a VM that sends more than this is not one to believe.
const (
	maxStdout = 1 << 20
	maxStderr = 64 << 10
)

func runCommand(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	stdout, stderr, err := capture.Run(cmd, maxStdout, maxStderr)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > 2000 {
			msg = msg[:2000] + "..."
		}
		return stdout, fmt.Errorf("%s %s: %w: %s", name, strings.Join(redact(args), " "), err, msg)
	}
	return stdout, nil
}

func redact(args []string) []string {
	if len(args) > 12 {
		return append(append([]string{}, args[:8]...), "...", args[len(args)-2], args[len(args)-1])
	}
	return args
}

func (r *Runtime) podman(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	full := append([]string{"exec", r.instance, "--force-noninteractive", "--", "podman"}, args...)
	return r.run(ctx, stdin, r.incus, full...)
}

type Spec struct {
	Name       string
	Target     string
	ScaleSet   string
	Repository string
	Image      string
	Memory     string
	CPUs       string
	PidsLimit  int
	Extra      []string
	JITConfig  string
}

const startScript = `IFS= read -r j || exit 97
` + jitEnv + `=$j
export ` + jitEnv + `
unset j
exec podman "$@"`

func runArgs(s Spec) []string {
	a := []string{
		"run", "--detach", "--rm",
		"--name", s.Name,
		"--label", LabelManaged + "=true",
		"--label", LabelTarget + "=" + s.Target,
		"--label", LabelScaleSet + "=" + s.ScaleSet,
		"--label", LabelRepository + "=" + s.Repository,
		"--init",
		"--pull=never",
		"--userns=auto",
		"--cap-drop=all",
		"--security-opt=no-new-privileges",
		"--pids-limit", strconv.Itoa(s.PidsLimit),
		"--env", jitEnv,
		"--user", "runner",
	}
	if s.Memory != "" {
		a = append(a, "--memory", s.Memory)
	}
	if s.CPUs != "" {
		a = append(a, "--cpus", s.CPUs)
	}
	a = append(a, s.Extra...)
	return append(a, s.Image, "/home/runner/run.sh")
}

func (r *Runtime) Start(ctx context.Context, s Spec) error {
	if s.JITConfig == "" || strings.ContainsAny(s.JITConfig, "\n\r") {
		return errors.New("invalid JIT configuration")
	}
	full := append([]string{"exec", r.instance, "--force-noninteractive", "--", "sh", "-c", startScript, "pumi-start"}, runArgs(s)...)
	_, err := r.run(ctx, strings.NewReader(s.JITConfig+"\n"), r.incus, full...)
	return err
}

func (r *Runtime) Remove(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := r.podman(ctx, nil, append([]string{"rm", "--force", "--ignore", "--time", "10"}, names...)...)
	return err
}

// timedOut is the exit status of timeout(1) when the command did not end in time.
const timedOut = 124

// Wait waits up to timeout for the container name to exit, and reports whether it exited (or was already gone) in
// time. timeout(1) bounds the wait inside the Runner VM too, so that a wait pumi gave up on does not stay there.
func (r *Runtime) Wait(ctx context.Context, name string, timeout time.Duration) (bool, error) {
	secs := max(1, int((timeout+time.Second-1)/time.Second))
	_, err := r.run(ctx, nil, r.incus, "exec", r.instance, "--force-noninteractive", "--",
		"timeout", strconv.Itoa(secs), "podman", "wait", "--ignore", name)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == timedOut && ctx.Err() == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *Runtime) List(ctx context.Context, target string) ([]string, error) {
	args := []string{"ps", "--all", "--filter", "label=" + LabelManaged + "=true"}
	if target != "" {
		args = append(args, "--filter", "label="+LabelTarget+"="+target)
	}
	args = append(args, "--format", "{{.Names}}")
	out, err := r.podman(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var names []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if n := strings.TrimSpace(sc.Text()); n != "" {
			names = append(names, n)
		}
	}
	return names, sc.Err()
}

func (r *Runtime) RemoveAll(ctx context.Context) ([]string, error) {
	names, err := r.List(ctx, "")
	if err != nil {
		return nil, err
	}
	return names, r.Remove(ctx, names...)
}

func (r *Runtime) Pull(ctx context.Context, image string) error {
	_, err := r.podman(ctx, nil, "pull", "--quiet", image)
	return err
}

// Ready runs true in the Runner VM: it fails until incus exec reaches the VM, as while the VM or its agent is starting.
func (r *Runtime) Ready(ctx context.Context) error {
	_, err := r.run(ctx, nil, r.incus, "exec", r.instance, "--force-noninteractive", "--", "true")
	return err
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Digests returns the digests in the registry of the local image (sha256:<hex>): first the digest of the manifest it
// was pulled by, then the others podman knows for it in repository, such as the digest of the index (manifest list)
// of a multi-platform image.
func (r *Runtime) Digests(ctx context.Context, image, repository string) ([]string, error) {
	out, err := r.podman(ctx, nil, "image", "inspect", "--format", "{{.Digest}}{{range .RepoDigests}}\n{{.}}{{end}}", image)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	first := strings.TrimSpace(lines[0])
	if !digestRe.MatchString(first) {
		return nil, fmt.Errorf("unexpected digest of %s: %q", image, first)
	}
	digests := []string{first}
	for _, l := range lines[1:] {
		repo, d, ok := strings.Cut(strings.TrimSpace(l), "@")
		if ok && repo == repository && digestRe.MatchString(d) && !slices.Contains(digests, d) {
			digests = append(digests, d)
		}
	}
	return digests, nil
}

// Tag adds the name tag to the local image.
func (r *Runtime) Tag(ctx context.Context, image, tag string) error {
	_, err := r.podman(ctx, nil, "tag", image, tag)
	return err
}
