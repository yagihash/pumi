package podman

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// runBusyScript runs busyScript on the processes in proc, with a podman that prints containers.
func runBusyScript(t *testing.T, proc, containers string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\ncat <<'EOF'\n"+containers+"EOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", busyScript, "pumi-busy", proc)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("err=%v stderr=%q", err, stderr.String())
	}
	return string(out)
}

func TestBusyFindsTheContainersWithAWorker(t *testing.T) {
	working, idle, split := strings.Repeat("a1", 32), strings.Repeat("b2", 32), strings.Repeat("c3", 32)
	proc := t.TempDir()
	for pid, p := range map[string][2]string{
		"10": {"Runner.Listener", "0::/machine.slice/libpod-" + working + ".scope/container"},
		"11": {"Runner.Worker", "0::/machine.slice/libpod-" + working + ".scope/container"},
		"12": {"Runner.Worker", "0::/machine.slice/libpod-" + working + ".scope/container"},
		"20": {"Runner.Listener", "0::/machine.slice/libpod-" + idle + ".scope/container"},
		"21": {"conmon", "0::/machine.slice/libpod-conmon-" + idle + ".scope"},
		"30": {"Runner.Worker", "0::/libpod_parent/libpod-" + split},
		"40": {"Runner.Worker", "0::/user.slice"},
	} {
		dir := filepath.Join(proc, pid)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for i, f := range []string{"comm", "cgroup"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte(p[i]+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A process that ended meanwhile.
	if err := os.Mkdir(filepath.Join(proc, "50"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := runBusyScript(t, proc, working+" pumi-a-1\n"+idle+" pumi-a-2\n"+split+" pumi-b-1\n")

	if n := strings.Count(out, "libpod-"+working); n != 1 {
		t.Errorf("the cgroup of two workers is printed %d times, want once:\n%s", n, out)
	}

	r, calls := fake(out)
	names, err := r.Busy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"pumi-a-1", "pumi-b-1"}; !slices.Equal(names, want) {
		t.Fatalf("names = %q, want %q; output:\n%s", names, want, out)
	}
	if want := []string{"exec", "vm", "--force-noninteractive", "--", "sh", "-c", busyScript, "pumi-busy", "/proc"}; !slices.Equal((*calls)[0].args, want) {
		t.Fatalf("args = %q", (*calls)[0].args)
	}
}

// On GitHub Actions a real runner runs this test: its worker must have the name busyScript looks for.
func TestBusyScriptFindsTheWorkerOfARealRunner(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" || runtime.GOOS != "linux" {
		t.Skip("not in a job of GitHub Actions on Linux")
	}
	if out := runBusyScript(t, "/proc", ""); !strings.Contains(out, "::/") {
		t.Fatalf("no cgroup of a Runner.Worker process in %q", out)
	}
}

func TestBusyFails(t *testing.T) {
	r := &Runtime{incus: "incus", instance: "vm", run: func(context.Context, io.Reader, string, ...string) ([]byte, error) {
		return nil, errors.New("boom")
	}}
	if names, err := r.Busy(context.Background()); err == nil {
		t.Fatalf("names = %q, want an error", names)
	}
}
