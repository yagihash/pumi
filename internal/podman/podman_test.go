package podman

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type call struct {
	name  string
	args  []string
	stdin string
}

func fake(out string) (*Runtime, *[]call) {
	var calls []call
	r := &Runtime{incus: "incus", instance: "vm", run: func(_ context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
		c := call{name: name, args: args}
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			c.stdin = string(b)
		}
		calls = append(calls, c)
		return []byte(out), nil
	}}
	return r, &calls
}

func TestStartPassesJITConfigOnStdinOnly(t *testing.T) {
	r, calls := fake("")
	secret := "c2VjcmV0LWppdC1jb25maWc="
	err := r.Start(context.Background(), Spec{
		Name: "pumi-x-1", Target: "0123abcd", ScaleSet: "x", Repository: "o/r", Image: "img:1", Memory: "2g", CPUs: "1", PidsLimit: 100,
		Extra: []string{"--read-only"}, JITConfig: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := (*calls)[0]
	if c.stdin != secret+"\n" {
		t.Fatalf("stdin = %q", c.stdin)
	}
	for _, a := range c.args {
		if strings.Contains(a, secret) {
			t.Fatalf("the JIT configuration is in the arguments: %q", a)
		}
	}
	if !slices.Equal(c.args[:7], []string{"exec", "vm", "--force-noninteractive", "--", "sh", "-c", startScript}) {
		t.Fatalf("prefix = %q", c.args[:7])
	}
	run := c.args[8:]
	if run[0] != "run" || run[len(run)-2] != "img:1" || run[len(run)-1] != "/home/runner/run.sh" {
		t.Fatalf("run args = %q", run)
	}
	for _, want := range []string{"--env " + jitEnv, "--name pumi-x-1", "--label pumi.managed=true", "--label pumi.target=0123abcd", "--label pumi.scale_set=x", "--label pumi.repository=o/r", "--userns=auto", "--cap-drop=all", "--memory 2g", "--cpus 1", "--pids-limit 100", "--read-only", "--pull=never"} {
		if !strings.Contains(strings.Join(run, " "), want) {
			t.Errorf("run args lack %q: %q", want, run)
		}
	}
}

func TestStartRejectsBadJITConfig(t *testing.T) {
	r, calls := fake("")
	for _, j := range []string{"", "a\nb"} {
		if err := r.Start(context.Background(), Spec{Name: "n", Image: "i", JITConfig: j}); err == nil {
			t.Errorf("Start accepted %q", j)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("commands ran: %v", *calls)
	}
}

func TestList(t *testing.T) {
	r, calls := fake("pumi-a-1\n\npumi-a-2\n")
	names, err := r.List(context.Background(), "0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"pumi-a-1", "pumi-a-2"}) {
		t.Fatalf("names = %q", names)
	}
	args := strings.Join((*calls)[0].args, " ")
	if !strings.Contains(args, "--filter label=pumi.managed=true --filter label=pumi.target=0123abcd") {
		t.Fatalf("args = %q", args)
	}
}

func TestRemoveAllListsEveryManagedContainer(t *testing.T) {
	r, calls := fake("pumi-a-1\npumi-a-0123abcd-2\n")
	names, err := r.RemoveAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"pumi-a-1", "pumi-a-0123abcd-2"}) {
		t.Fatalf("names = %q", names)
	}
	list := strings.Join((*calls)[0].args, " ")
	if strings.Contains(list, LabelTarget) || strings.Contains(list, LabelScaleSet) || !strings.Contains(list, "--filter label=pumi.managed=true") {
		t.Fatalf("list args = %q, want every container with pumi.managed=true", list)
	}
	rm := (*calls)[1].args
	if !slices.Contains(rm, "rm") || !slices.Contains(rm, "pumi-a-1") || !slices.Contains(rm, "pumi-a-0123abcd-2") {
		t.Fatalf("rm args = %q", rm)
	}
}

func TestRemoveNothing(t *testing.T) {
	r, calls := fake("")
	if err := r.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 {
		t.Fatalf("commands ran: %v", *calls)
	}
}

func TestWait(t *testing.T) {
	exit := func(code string) error { return exec.Command("sh", "-c", "exit "+code).Run() }
	cases := []struct {
		name    string
		err     error
		exited  bool
		wantErr bool
	}{
		{"exited", nil, true, false},
		{"timed out", exit("124"), false, false},
		{"failed", exit("125"), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			r := &Runtime{incus: "incus", instance: "vm", run: func(_ context.Context, _ io.Reader, _ string, a ...string) ([]byte, error) {
				args = a
				return nil, tc.err
			}}
			exited, err := r.Wait(context.Background(), "pumi-a-1", 1500*time.Millisecond)
			if exited != tc.exited || (err != nil) != tc.wantErr {
				t.Fatalf("exited=%v err=%v", exited, err)
			}
			want := []string{"exec", "vm", "--force-noninteractive", "--", "timeout", "2", "podman", "wait", "--ignore", "pumi-a-1"}
			if !slices.Equal(args, want) {
				t.Fatalf("args = %q, want %q", args, want)
			}
		})
	}
}

func TestWaitCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &Runtime{incus: "incus", instance: "vm", run: func(context.Context, io.Reader, string, ...string) ([]byte, error) {
		return nil, exec.Command("sh", "-c", "exit 124").Run()
	}}
	if exited, err := r.Wait(ctx, "pumi-a-1", time.Minute); exited || err == nil {
		t.Fatalf("exited=%v err=%v, want an error when the wait was canceled", exited, err)
	}
}

func TestReady(t *testing.T) {
	r, calls := fake("")
	if err := r.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"exec", "vm", "--force-noninteractive", "--", "true"}
	if len(*calls) != 1 || (*calls)[0].name != "incus" || !slices.Equal((*calls)[0].args, want) {
		t.Fatalf("calls = %+v, want incus %v", *calls, want)
	}
}

func TestDigests(t *testing.T) {
	a, b, c := "sha256:"+strings.Repeat("aa", 32), "sha256:"+strings.Repeat("bb", 32), "sha256:"+strings.Repeat("cc", 32)
	r, calls := fake(a + "\nghcr.io/o/i@" + a + "\nghcr.io/o/i@" + b + "\nghcr.io/o/other@" + c + "\n")
	got, err := r.Digests(context.Background(), "ghcr.io/o/i:latest", "ghcr.io/o/i")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{a, b}) {
		t.Fatalf("Digests = %q", got)
	}
	want := []string{"exec", "vm", "--force-noninteractive", "--", "podman", "image", "inspect", "--format", "{{.Digest}}{{range .RepoDigests}}\n{{.}}{{end}}", "ghcr.io/o/i:latest"}
	if !slices.Equal((*calls)[0].args, want) {
		t.Fatalf("args = %q", (*calls)[0].args)
	}
	for _, out := range []string{"", "<none>", "sha256:abc", "\nghcr.io/o/i@" + a} {
		r, _ := fake(out)
		if _, err := r.Digests(context.Background(), "i", "i"); err == nil {
			t.Errorf("Digests accepted %q", out)
		}
	}
}

func TestTag(t *testing.T) {
	r, calls := fake("")
	if err := r.Tag(context.Background(), "ghcr.io/o/i@sha256:x", "ghcr.io/o/i:pumi-verified"); err != nil {
		t.Fatal(err)
	}
	want := []string{"exec", "vm", "--force-noninteractive", "--", "podman", "tag", "ghcr.io/o/i@sha256:x", "ghcr.io/o/i:pumi-verified"}
	if !slices.Equal((*calls)[0].args, want) {
		t.Fatalf("args = %q", (*calls)[0].args)
	}
}

// Every command in the Runner VM has a deadline, whatever context its caller gives: a VM that does not answer must
// not hold up the caller for good.
func TestCommandsHaveADeadline(t *testing.T) {
	var left time.Duration
	r := &Runtime{incus: "incus", instance: "vm", run: func(ctx context.Context, _ io.Reader, _ string, _ ...string) ([]byte, error) {
		d, ok := ctx.Deadline()
		if !ok {
			t.Error("the command has no deadline")
		}
		left = time.Until(d)
		return []byte("sha256:" + strings.Repeat("aa", 32)), nil
	}}
	ctx := context.Background()
	cases := []struct {
		name string
		call func() error
		want time.Duration
	}{
		{"Start", func() error { return r.Start(ctx, Spec{Name: "n", Image: "i", JITConfig: "j"}) }, startTimeout},
		{"Remove", func() error { return r.Remove(ctx, "n") }, removeTimeout},
		{"Wait", func() error { _, err := r.Wait(ctx, "n", 20*time.Second); return err }, 20*time.Second + waitGrace},
		{"List", func() error { _, err := r.List(ctx, ""); return err }, listTimeout},
		{"Pull", func() error { return r.Pull(ctx, "i") }, pullTimeout},
		{"Ready", func() error { return r.Ready(ctx) }, briefTimeout},
		{"Digests", func() error { _, err := r.Digests(ctx, "i", "i"); return err }, briefTimeout},
		{"Tag", func() error { return r.Tag(ctx, "i", "t") }, briefTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			left = 0
			if err := tc.call(); err != nil {
				t.Fatal(err)
			}
			if left > tc.want || left < tc.want-10*time.Second {
				t.Fatalf("the command may take %v, want %v", left.Round(time.Second), tc.want)
			}
		})
	}
}

// hangingIncus is the path of a command that takes the place of incus and does not answer.
func hangingIncus(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "incus")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'the agent does not answer' >&2\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExecEndsACommandThatDoesNotAnswer(t *testing.T) {
	r := New(hangingIncus(t), "vm")
	begin := time.Now()
	_, err := r.exec(context.Background(), 200*time.Millisecond, nil, "true")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no answer from the Runner VM in 200ms") {
		t.Fatalf("err = %v, want one that says the Runner VM did not answer in time", err)
	}
	if !strings.Contains(err.Error(), "the agent does not answer") {
		t.Fatalf("err = %v, want what the command wrote to its standard error", err)
	}
	if d := time.Since(begin); d > 20*time.Second {
		t.Fatalf("exec took %v: the command was not ended", d)
	}
}

// A command that its caller gave up on is not reported as a Runner VM that does not answer.
func TestExecOfACallerThatGaveUp(t *testing.T) {
	r := New(hangingIncus(t), "vm")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := r.exec(ctx, time.Hour, nil, "true")
	if err == nil || strings.Contains(err.Error(), "no answer from the Runner VM") {
		t.Fatalf("err = %v, want the error of the command only", err)
	}
}
