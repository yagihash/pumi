package pool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

func TestTakeStatsCountsTheSharedCap(t *testing.T) {
	capacity := NewCapacity(1)
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 2}, capacity)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	if err := s.Scale(ctx, stats(3)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Second)
	s.Reconcile(ctx)
	now = now.Add(10 * time.Second)

	st := s.TakeStats()
	want := Stats{Idle: 1, Assigned: 3, Want: 2, OverTargetMax: 2, CapDenied: 1, CapWait: 30 * time.Second}
	if st != want {
		t.Fatalf("stats=%+v, want %+v", st, want)
	}

	// The wait goes on: the next stats count it from the last call only.
	now = now.Add(5 * time.Second)
	var name string
	for n := range rt.containers {
		name = n
	}
	done := &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}},
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
	}
	if err := s.Scale(ctx, done); err != nil {
		t.Fatal(err)
	}
	// The runner of the job holds its slot until it exits; the next one starts after that.
	s.drains.Wait()
	s.Reconcile(ctx)
	now = now.Add(time.Minute)
	st = s.TakeStats()
	want = Stats{Idle: 1, Want: 1, CapWait: 5 * time.Second}
	if st != want {
		t.Fatalf("stats=%+v, want %+v", st, want)
	}
	if st := s.TakeStats(); st.CapWait != 0 || st.CapDenied != 0 {
		t.Fatalf("stats=%+v, want no wait after the cap let the target have what it wanted", st)
	}
}

func TestCapWaitEndsWhenASlotIsTakenEvenIfTheStartFails(t *testing.T) {
	capacity := NewCapacity(1)
	if !capacity.TryAcquire() {
		t.Fatal("could not take the only slot")
	}
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, capacity)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	s.Reconcile(ctx)
	now = now.Add(10 * time.Second)
	capacity.Release()
	rt.failStart = true
	s.Reconcile(ctx)
	now = now.Add(time.Minute)

	if st := s.TakeStats(); st.CapDenied != 1 || st.CapWait != 10*time.Second {
		t.Fatalf("stats=%+v, want one wait of 10s", st)
	}
}

func TestLogStats(t *testing.T) {
	var buf bytes.Buffer
	base := slog.New(slog.NewJSONHandler(&buf, nil))
	capacity := NewCapacity(3)
	var runs []*targetRun
	for i, tg := range []config.Target{
		{Repository: "o/a", ScaleSet: "x", MinIdle: 1, MaxRunners: 2},
		{Repository: "o/b", ScaleSet: "x", MinIdle: 0, MaxRunners: 2},
	} {
		s, _, _, _ := newTestScaler(t, tg, capacity)
		log := targetLogger(base, tg, i+1)
		s.log = log
		runs = append(runs, &targetRun{t: tg, scaler: s, log: log})
	}
	ctx := context.Background()
	if err := runs[0].scaler.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	if err := runs[1].scaler.Scale(ctx, stats(2)); err != nil {
		t.Fatal(err)
	}
	for line := range bytes.Lines(buf.Bytes()) {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec["msg"] != "runner started" {
			continue
		}
		for _, k := range []string{"startup_ms", "jit_ms", "podman_run_ms"} {
			if _, ok := rec[k].(float64); !ok {
				t.Errorf("runner started has no %s: %s", k, line)
			}
		}
	}
	buf.Reset()

	logStats(ctx, base, capacity, newFakeRuntime(), runs)

	var targets []map[string]any
	var total map[string]any
	sc := bufio.NewScanner(&buf)
	for sc.Scan() {
		if dups := duplicateKeys(t, sc.Bytes()); len(dups) > 0 {
			t.Errorf("keys %v appear twice in %s", dups, sc.Bytes())
		}
		var rec map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		switch rec["msg"] {
		case "stats":
			targets = append(targets, rec)
		case "stats total":
			total = rec
		}
	}
	if len(targets) != 2 || total == nil {
		t.Fatalf("records:\n%s", buf.String())
	}
	if targets[0]["repository"] != "o/a" || targets[0]["idle"] != 2.0 || targets[0]["want"] != 2.0 {
		t.Errorf("stats of o/a: %v", targets[0])
	}
	if targets[1]["repository"] != "o/b" || targets[1]["idle"] != 1.0 || targets[1]["want"] != 2.0 || targets[1]["cap_denied"] != 1.0 {
		t.Errorf("stats of o/b: %v", targets[1])
	}
	if total["idle"] != 3.0 || total["shared_used"] != 3.0 || total["shared_max"] != 3.0 || total["cap_denied"] != 1.0 || total["assigned"] != 3.0 {
		t.Errorf("stats total: %v", total)
	}
}

// The stats of a target that is held up (its scaler holds its lock while it starts a runner) do not keep pumi from
// stopping.
func TestLogStatsDoesNotHoldUpTheStop(t *testing.T) {
	s, _, _, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 1}, NewCapacity(1))
	log, buf := jsonLog()
	runs := []*targetRun{{t: s.target, scaler: s, log: log}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	s.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		logStats(ctx, log, NewCapacity(1), newFakeRuntime(), runs)
	}()
	ended := false
	select {
	case <-done:
		ended = true
	case <-time.After(5 * time.Second):
	}
	s.mu.Unlock()
	if !ended {
		t.Fatal("the stats waited for the target that was held up after pumi was told to stop")
	}
	if buf.String() != "" {
		t.Fatalf("stats were written without those of every target:\n%s", buf.String())
	}
}

// statsRecords returns the records of log by their message, one of each.
func statsRecords(t *testing.T, log []byte) map[string]map[string]any {
	t.Helper()
	recs := map[string]map[string]any{}
	for line := range bytes.Lines(log) {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		recs[rec["msg"].(string)] = rec
	}
	return recs
}

// A runner that runs a job counts as busy before GitHub says that the job started, and is then kept like any busy one.
func TestLogStatsCountsRunnersWithAJobBeforeJobStarted(t *testing.T) {
	capacity := NewCapacity(4)
	s, c, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 4}, capacity)
	ctx := context.Background()
	if err := s.Scale(ctx, stats(2)); err != nil {
		t.Fatal(err)
	}
	var working string
	for n := range rt.containers {
		working = n
	}
	rt.busy = []string{working, "runner-of-another-target"}
	log, buf := jsonLog()
	logStats(ctx, log, capacity, rt, []*targetRun{{t: s.target, scaler: s, log: log}})
	recs := statsRecords(t, []byte(buf.String()))
	for _, msg := range []string{"stats", "stats total"} {
		if r := recs[msg]; r == nil || r["busy"] != 1.0 || r["idle"] != 1.0 {
			t.Errorf("%s: %v, want one busy and one idle", msg, r)
		}
	}

	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	if idle, busy := s.Counts(); idle != 0 || busy != 1 || !rt.has(working) || len(c.removed) != 1 {
		t.Fatalf("idle=%d busy=%d removed=%v, want only the idle runner retired", idle, busy, c.removed)
	}
}

func TestLogStatsWhenTheRunnerVMDoesNotTellWhoIsBusy(t *testing.T) {
	capacity := NewCapacity(4)
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 4}, capacity)
	ctx := context.Background()
	if err := s.Scale(ctx, stats(2)); err != nil {
		t.Fatal(err)
	}
	var started string
	for n := range rt.containers {
		started = n
	}
	msg := stats(2)
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: started}}
	if err := s.Scale(ctx, msg); err != nil {
		t.Fatal(err)
	}
	rt.busyErr = errors.New("boom")
	log, buf := jsonLog()
	logStats(ctx, log, capacity, rt, []*targetRun{{t: s.target, scaler: s, log: log}})
	recs := statsRecords(t, []byte(buf.String()))
	if r := recs["stats total"]; r == nil || r["busy"] != 1.0 || r["idle"] != 1.0 {
		t.Errorf("stats total: %v, want the runner with a job started message busy", r)
	}
	warned := false
	for _, r := range recs {
		warned = warned || r["level"] == "WARN"
		if r["level"] == "ERROR" {
			t.Errorf("logged an error: %v", r)
		}
	}
	if !warned {
		t.Error("the failure was not logged")
	}
}

func TestLogStatsAsksTheRunnerVMOnlyWhenThereAreRunners(t *testing.T) {
	rt := newFakeRuntime()
	logStats(context.Background(), discardLog(), NewCapacity(1), rt, nil)
	if rt.busyCalls != 0 {
		t.Fatalf("asked %d times with no runner", rt.busyCalls)
	}
}
