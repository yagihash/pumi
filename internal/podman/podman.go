package podman

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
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

func runCommand(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 2000 {
			msg = msg[:2000] + "..."
		}
		return stdout.Bytes(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(redact(args), " "), err, msg)
	}
	return stdout.Bytes(), nil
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
