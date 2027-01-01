package pool

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/podman"
)

// removedRecord completes the job of a runner whose usage is read by usage, and returns the "runner removed" record.
func removedRecord(t *testing.T, usageTimeout time.Duration, usage func(ctx context.Context, rt *fakeRuntime, name string) (podman.Usage, error)) map[string]any {
	t.Helper()
	target := config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}
	capacity := NewCapacity(2)
	s, _, rt, _ := newTestScaler(t, target, capacity)
	log := &logBuffer{}
	s.log = targetLogger(slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})), target, 7)
	s.usageTimeout = usageTimeout
	rt.usage = func(ctx context.Context, name string) (podman.Usage, error) { return usage(ctx, rt, name) }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	if rt.has(name) || capacity.Used() != 0 {
		t.Fatalf("containers=%v used=%d, want the runner removed", rt.containers, capacity.Used())
	}
	var removed map[string]any
	for line := range strings.Lines(log.String()) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec["level"] == "WARN" || rec["level"] == "ERROR" {
			t.Errorf("unexpected %s", line)
		}
		if rec["msg"] == "runner removed" {
			removed = rec
		}
	}
	if removed == nil || removed["repository"] != "o/r" || removed["exit"] != "exited" {
		t.Fatalf("runner removed = %v, want one of o/r that exited; log:\n%s", removed, log.String())
	}
	return removed
}

func wantNoUsage(t *testing.T, rec map[string]any) {
	t.Helper()
	for _, k := range []string{"mem_peak_mib", "cpu_s"} {
		if v, ok := rec[k]; ok {
			t.Errorf("%s=%v, want none", k, v)
		}
	}
}

func TestRemovedRunnerLogsItsUsage(t *testing.T) {
	rec := removedRecord(t, time.Minute, func(_ context.Context, rt *fakeRuntime, name string) (podman.Usage, error) {
		if !rt.has(name) {
			return podman.Usage{}, errors.New("read after the container exited")
		}
		return podman.Usage{MemoryPeak: 700<<20 + 300<<10, CPU: 83456789 * time.Microsecond}, nil
	})
	if rec["mem_peak_mib"] != 700.3 || rec["cpu_s"] != 83.46 {
		t.Fatalf("mem_peak_mib=%v cpu_s=%v, want 700.3 and 83.46", rec["mem_peak_mib"], rec["cpu_s"])
	}
}

func TestRemovedRunnerWithoutUsage(t *testing.T) {
	wantNoUsage(t, removedRecord(t, time.Minute, func(context.Context, *fakeRuntime, string) (podman.Usage, error) {
		return podman.Usage{}, errors.New("no such container")
	}))
}

func TestSlowUsageDoesNotHoldUpTheRemoval(t *testing.T) {
	wantNoUsage(t, removedRecord(t, 20*time.Millisecond, func(ctx context.Context, _ *fakeRuntime, _ string) (podman.Usage, error) {
		select {
		case <-ctx.Done():
			return podman.Usage{}, ctx.Err()
		case <-time.After(10 * time.Second):
			return podman.Usage{}, errors.New("the reading was not ended")
		}
	}))
}
