package podman

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// runUsageScript runs usageScript on the cgroups in root, with a podman that runs the shell commands podman.
func runUsageScript(t *testing.T, root, podman string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\n"+podman+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", usageScript, "pumi-usage", "pumi-a-1", root)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := cmd.Output()
	return string(out), err
}

func writeCgroup(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, content := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const cpuStat = "usage_usec 83456789\nuser_usec 70000000\nsystem_usec 13456789\nnr_periods 0\n"

func TestUsage(t *testing.T) {
	root := t.TempDir()
	writeCgroup(t, filepath.Join(root, "machine.slice/libpod-abc.scope"), map[string]string{"memory.peak": "734003200\n", "cpu.stat": cpuStat})
	out, err := runUsageScript(t, root, `[ "$1 $2 $3 $5" = "container inspect --format pumi-a-1" ] && echo /machine.slice/libpod-abc.scope`)
	if err != nil {
		t.Fatal(err)
	}

	r, calls := fake(out)
	u, err := r.Usage(context.Background(), "pumi-a-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Usage{MemoryPeak: 700 << 20, CPU: 83456789 * time.Microsecond}); u != want {
		t.Fatalf("usage = %+v, want %+v", u, want)
	}
	if want := []string{"exec", "vm", "--force-noninteractive", "--", "sh", "-c", usageScript, "pumi-usage", "pumi-a-1", "/sys/fs/cgroup"}; len(*calls) != 1 || !slices.Equal((*calls)[0].args, want) {
		t.Fatalf("calls = %q", *calls)
	}
}

func TestUsageScriptFailsWithoutTheContainersCgroup(t *testing.T) {
	root := t.TempDir()
	// The files of the whole VM, which must not pass for those of the container.
	writeCgroup(t, root, map[string]string{"memory.peak": "1\n", "cpu.stat": cpuStat})
	for name, podman := range map[string]string{
		"no such container": "exit 125",
		"no path":           "echo",
		"the root":          "echo /",
		"cgroup is gone":    "echo /machine.slice/libpod-gone.scope",
	} {
		if out, err := runUsageScript(t, root, podman); err == nil || out != "" {
			t.Errorf("%s: out=%q err=%v, want an error", name, out, err)
		}
	}
}

func TestUsageRejectsUnexpectedOutput(t *testing.T) {
	for _, out := range []string{"", "max\n" + cpuStat, "1024\n", "1024\nuser_usec 1\n", "1024\nusage_usec x\n"} {
		r, _ := fake(out)
		if u, err := r.Usage(context.Background(), "pumi-a-1"); err == nil {
			t.Errorf("%q: usage = %+v, want an error", strings.TrimSpace(out), u)
		}
	}
}
