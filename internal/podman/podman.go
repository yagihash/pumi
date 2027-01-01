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

// How long pumi lets a command in the Runner VM take. Each is many times what the command takes: it is there to end a
// command that does not answer at all (the VM froze, its agent or podman hangs), which would otherwise hold up its
// caller for good, and not to hurry a slow one.
const (
	// With --userns=auto, the first container of an image may wait for podman to copy the image's layers.
	startTimeout = 5 * time.Minute
	// podman rm --force gives each container 10 seconds to stop before it kills it.
	removeTimeout = 3 * time.Minute
	listTimeout   = time.Minute
	// The stats wait for it, and are written every minute.
	busyTimeout = 20 * time.Second
	// A first pull of the runner image over a slow line.
	pullTimeout = 30 * time.Minute
	// true, image inspect, tag, the usage of a container.
	briefTimeout = time.Minute
	// waitGrace is how much longer than the timeout(1) in the VM pumi waits for podman wait to answer.
	waitGrace = time.Minute
)

// exec runs args in the Runner VM, for at most timeout.
func (r *Runtime) exec(ctx context.Context, timeout time.Duration, stdin io.Reader, args ...string) ([]byte, error) {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	full := append([]string{"exec", r.instance, "--force-noninteractive", "--"}, args...)
	out, err := r.run(tctx, stdin, r.incus, full...)
	if err != nil && tctx.Err() != nil && ctx.Err() == nil {
		return out, fmt.Errorf("no answer from the Runner VM in %s (%w): %w", timeout, context.DeadlineExceeded, err)
	}
	return out, err
}

func (r *Runtime) podman(ctx context.Context, timeout time.Duration, stdin io.Reader, args ...string) ([]byte, error) {
	return r.exec(ctx, timeout, stdin, append([]string{"podman"}, args...)...)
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
	_, err := r.exec(ctx, startTimeout, strings.NewReader(s.JITConfig+"\n"), append([]string{"sh", "-c", startScript, "pumi-start"}, runArgs(s)...)...)
	return err
}

func (r *Runtime) Remove(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := r.podman(ctx, removeTimeout, nil, append([]string{"rm", "--force", "--ignore", "--time", "10"}, names...)...)
	return err
}

// timedOut is the exit status of timeout(1) when the command did not end in time.
const timedOut = 124

// Wait waits up to timeout for the container name to exit, and reports whether it exited (or was already gone) in
// time. timeout(1) bounds the wait inside the Runner VM too, so that a wait pumi gave up on does not stay there.
func (r *Runtime) Wait(ctx context.Context, name string, timeout time.Duration) (bool, error) {
	secs := max(1, int((timeout+time.Second-1)/time.Second))
	_, err := r.exec(ctx, timeout+waitGrace, nil, "timeout", strconv.Itoa(secs), "podman", "wait", "--ignore", name)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == timedOut && ctx.Err() == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Usage is what a container has used since it started.
type Usage struct {
	// MemoryPeak is the most memory it used at one time, in bytes.
	MemoryPeak int64
	CPU        time.Duration
}

// usageScript prints memory.peak and cpu.stat of the cgroup of the container $1, below $2 (/sys/fs/cgroup). Without a path,
// it would read the cgroup of the whole VM.
const usageScript = `p=$(podman container inspect --format '{{.State.CgroupPath}}' "$1") || exit
case "$p" in
/?*) exec cat "$2$p/memory.peak" "$2$p/cpu.stat" ;;
esac
echo "no cgroup of $1: '$p'" >&2
exit 1`

// Usage reads what the container name has used so far. It fails once the container has exited: its cgroup is gone then.
func (r *Runtime) Usage(ctx context.Context, name string) (Usage, error) {
	out, err := r.exec(ctx, briefTimeout, nil, "sh", "-c", usageScript, "pumi-usage", name, "/sys/fs/cgroup")
	if err != nil {
		return Usage{}, err
	}
	return parseUsage(string(out))
}

func parseUsage(out string) (Usage, error) {
	first, stat, _ := strings.Cut(out, "\n")
	peak, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil {
		return Usage{}, fmt.Errorf("unexpected memory.peak: %w", err)
	}
	for l := range strings.Lines(stat) {
		v, ok := strings.CutPrefix(l, "usage_usec ")
		if !ok {
			continue
		}
		usec, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return Usage{}, fmt.Errorf("unexpected usage_usec in cpu.stat: %w", err)
		}
		return Usage{MemoryPeak: peak, CPU: time.Duration(usec) * time.Microsecond}, nil
	}
	return Usage{}, errors.New("no usage_usec in cpu.stat")
}

func (r *Runtime) List(ctx context.Context, target string) ([]string, error) {
	args := []string{"ps", "--all", "--filter", "label=" + LabelManaged + "=true"}
	if target != "" {
		args = append(args, "--filter", "label="+LabelTarget+"="+target)
	}
	args = append(args, "--format", "{{.Names}}")
	out, err := r.podman(ctx, listTimeout, nil, args...)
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

// busyScript prints the cgroups that have a process named Runner.Worker, and then the ID and the name of each container of
// pumi. It reads the processes from $1 (/proc) with the shell alone, and runs nothing inside the containers, whose files
// and processes belong to the jobs. A process may end while it is looked at. A job can name any number of its processes Runner.Worker:
// each cgroup is printed once, so that they cannot make the output too long.
const busyScript = `seen=" "
for d in "$1"/[0-9]*; do
  c=
  { IFS= read -r c <"$d/comm"; } 2>/dev/null
  [ "$c" = Runner.Worker ] || continue
  g=
  { IFS= read -r g <"$d/cgroup"; } 2>/dev/null
  case "$seen" in *" $g "*) continue ;; esac
  seen="$seen$g "
  printf '%s\n' "$g"
done
exec podman ps --no-trunc --filter label=` + LabelManaged + `=true --format "{{.ID}} {{.Names}}"`

// containerCgroupRe finds the ID of the container in the cgroup of one of its processes, as the VM sees it, such as
// 0::/machine.slice/libpod-<ID>.scope/container. (That of conmon, outside the container, is libpod-conmon-<ID>.)
var containerCgroupRe = regexp.MustCompile(`/libpod-([0-9a-f]{64})\b`)

// Busy returns the names of the containers whose runner is running a job. The runner (Runner.Listener) starts a
// Runner.Worker process for a job and waits for it to end; there is none while it waits for a job.
func (r *Runtime) Busy(ctx context.Context) ([]string, error) {
	out, err := r.exec(ctx, busyTimeout, nil, "sh", "-c", busyScript, "pumi-busy", "/proc")
	if err != nil {
		return nil, err
	}
	return parseBusy(string(out)), nil
}

func parseBusy(out string) []string {
	working := map[string]bool{}
	var names []string
	for l := range strings.Lines(out) {
		l = strings.TrimSpace(l)
		if m := containerCgroupRe.FindStringSubmatch(l); m != nil {
			working[m[1]] = true
		} else if id, name, ok := strings.Cut(l, " "); ok && working[id] {
			names = append(names, name)
		}
	}
	return names
}

func (r *Runtime) RemoveAll(ctx context.Context) ([]string, error) {
	names, err := r.List(ctx, "")
	if err != nil {
		return nil, err
	}
	return names, r.Remove(ctx, names...)
}

func (r *Runtime) Pull(ctx context.Context, image string) error {
	_, err := r.podman(ctx, pullTimeout, nil, "pull", "--quiet", image)
	return err
}

// Ready runs true in the Runner VM: it fails until incus exec reaches the VM, as while the VM or its agent is starting.
func (r *Runtime) Ready(ctx context.Context) error {
	_, err := r.exec(ctx, briefTimeout, nil, "true")
	return err
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Digests returns the digests in the registry of the local image (sha256:<hex>): first the digest of the manifest it
// was pulled by, then the others podman knows for it in repository, such as the digest of the index (manifest list)
// of a multi-platform image.
func (r *Runtime) Digests(ctx context.Context, image, repository string) ([]string, error) {
	out, err := r.podman(ctx, briefTimeout, nil, "image", "inspect", "--format", "{{.Digest}}{{range .RepoDigests}}\n{{.}}{{end}}", image)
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
	_, err := r.podman(ctx, briefTimeout, nil, "tag", image, tag)
	return err
}
