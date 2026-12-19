package podman

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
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
