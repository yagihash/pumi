package pool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

// duplicateKeys returns the top-level keys that appear more than once in one
// JSON object. Decoding into a map would keep only the last value, so the
// keys are read token by token.
func duplicateKeys(t *testing.T, line []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(line))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %s", line)
	}
	seen := map[string]bool{}
	var dups []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("read key of %s: %v", line, err)
		}
		key := tok.(string)
		if seen[key] {
			dups = append(dups, key)
		}
		seen[key] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("read value of %q in %s: %v", key, line, err)
		}
	}
	return dups
}

// TestLogsDoNotRepeatTargetKeys drives a scaler with the logger the manager
// gives it and checks that no record repeats a key the logger already has.
func TestLogsDoNotRepeatTargetKeys(t *testing.T) {
	var buf bytes.Buffer
	target := config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 2}
	log := targetLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), target, 7)

	s, _, rt, _ := newTestScaler(t, target, NewCapacity(1))
	s.log = log
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()

	if err := s.Scale(ctx, stats(2)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	started := &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{
		RunnerName:     name,
		JobMessageBase: scaleset.JobMessageBase{RepositoryName: "r", JobDisplayName: "build", WorkflowRunID: 1},
	}}}
	if err := s.Scale(ctx, started); err != nil {
		t.Fatal(err)
	}
	done := &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{
		RunnerName:     name,
		Result:         "succeeded",
		JobMessageBase: scaleset.JobMessageBase{RepositoryName: "r", JobDisplayName: "build", WorkflowRunID: 1},
	}}}
	if err := s.Scale(ctx, done); err != nil {
		t.Fatal(err)
	}
	// The runner of the completed job is exiting meanwhile, on a goroutine of its own. The stray carries the target's
	// label, as List filters by it: Reconcile finds it and logs its removal.
	rt.add("pumi-a-stray", s.target.ID())
	s.Reconcile(ctx)
	s.Shutdown(ctx)

	if !strings.Contains(buf.String(), `"msg":"removing untracked containers"`) {
		t.Fatalf("the stray container was not found, so its record was not checked:\n%s", buf.String())
	}
	var jobStarted int
	sc := bufio.NewScanner(&buf)
	for sc.Scan() {
		line := sc.Bytes()
		if dups := duplicateKeys(t, line); len(dups) > 0 {
			t.Errorf("keys %v appear twice in %s", dups, line)
		}
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec["msg"] == "job started" {
			jobStarted++
			if rec["repository"] != "o/r" {
				t.Errorf("repository=%v in %s, want the target's o/r", rec["repository"], line)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if jobStarted != 1 {
		t.Fatalf("job started logged %d times, want 1:\n%s", jobStarted, buf.String())
	}
}
