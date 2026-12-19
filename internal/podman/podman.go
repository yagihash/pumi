// Package podman starts and removes runner containers with podman inside the Runner VM, through `incus exec`.
//
// `incus exec` talks to the incus-agent in the VM over vsock, so the host needs no network path into the VM, and the VM and
// its containers have none to the host apart from what incusbr0 allows (DHCP and DNS).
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
)

const (
	// LabelManaged marks every container that pumi started. Only containers with it are ever listed or removed.
	LabelManaged = "pumi.managed"
	// LabelScaleSet is the scale set the runner belongs to.
	LabelScaleSet = "pumi.scale_set"

	// jitEnv is how the official runner image takes the JIT configuration (run.sh passes it to the listener).
	jitEnv = "ACTIONS_RUNNER_INPUT_JITCONFIG"
)

// Runtime runs podman in one Incus instance.
type Runtime struct {
	incus    string
	instance string
	// run runs a command with stdin and returns its stdout. Tests replace it.
	run func(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error)
}

// New returns a Runtime that uses the incus CLI at incusCmd and the VM named instance.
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

// redact shortens the arguments for an error message. No argument carries a secret (the JIT configuration goes through
// stdin), but `podman run` has many and the image and the name are what matter.
func redact(args []string) []string {
	if len(args) > 12 {
		return append(append([]string{}, args[:8]...), "...", args[len(args)-2], args[len(args)-1])
	}
	return args
}

// podman runs `incus exec <instance> --force-noninteractive -- podman <args>`.
func (r *Runtime) podman(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	full := append([]string{"exec", r.instance, "--force-noninteractive", "--", "podman"}, args...)
	return r.run(ctx, stdin, r.incus, full...)
}

// Spec is one runner container.
type Spec struct {
	Name      string
	ScaleSet  string
	Image     string
	Memory    string
	CPUs      string
	PidsLimit int
	Extra     []string
	// JITConfig is the encoded JIT configuration of the runner. It is a credential (it registers a runner of the
	// repository): it is passed through stdin, never as an argument, so that it is not in any process's command line on the
	// host or in the VM.
	JITConfig string
}

// startScript reads the JIT configuration from stdin into the environment, then runs podman with the given arguments,
// which name the variable without a value (`--env NAME`), so that podman copies it from its own environment.
const startScript = `IFS= read -r j || exit 97
` + jitEnv + `=$j
export ` + jitEnv + `
unset j
exec podman "$@"`

// runArgs is the argument list of `podman run` for a spec.
func runArgs(s Spec) []string {
	a := []string{
		"run", "--detach", "--rm",
		"--name", s.Name,
		"--label", LabelManaged + "=true",
		"--label", LabelScaleSet + "=" + s.ScaleSet,
		// catatonit as PID 1 reaps the processes that the jobs leave behind.
		"--init",
		// The image is pulled ahead (Pull); a missing image is an error, not a slow pull while a job waits.
		"--pull=never",
		// A user namespace of its own for each container: root in one is an unprivileged, unique ID range in the VM.
		"--userns=auto",
		// The runner runs as the user "runner" and needs no capability. No sudo either: no-new-privileges stops setuid.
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

// Start starts the runner container of s, detached. The container removes itself when the runner exits (after its one job).
func (r *Runtime) Start(ctx context.Context, s Spec) error {
	if s.JITConfig == "" || strings.ContainsAny(s.JITConfig, "\n\r") {
		return errors.New("invalid JIT configuration")
	}
	full := append([]string{"exec", r.instance, "--force-noninteractive", "--", "sh", "-c", startScript, "pumi-start"}, runArgs(s)...)
	_, err := r.run(ctx, strings.NewReader(s.JITConfig+"\n"), r.incus, full...)
	return err
}

// Remove removes the container name, killing the runner if it still runs. A container that is not there is not an error.
func (r *Runtime) Remove(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := r.podman(ctx, nil, append([]string{"rm", "--force", "--ignore", "--time", "10"}, names...)...)
	return err
}

// List returns the names of the containers that pumi started, of every state. With scaleSet, only those of that scale set.
func (r *Runtime) List(ctx context.Context, scaleSet string) ([]string, error) {
	args := []string{"ps", "--all", "--filter", "label=" + LabelManaged + "=true"}
	if scaleSet != "" {
		args = append(args, "--filter", "label="+LabelScaleSet+"="+scaleSet)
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

// RemoveAll removes every container that pumi started.
func (r *Runtime) RemoveAll(ctx context.Context) ([]string, error) {
	names, err := r.List(ctx, "")
	if err != nil {
		return nil, err
	}
	return names, r.Remove(ctx, names...)
}

// Pull pulls image into the VM's image store.
func (r *Runtime) Pull(ctx context.Context, image string) error {
	_, err := r.podman(ctx, nil, "pull", "--quiet", image)
	return err
}
