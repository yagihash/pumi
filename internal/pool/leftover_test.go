package pool

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/state"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestRetryRemovesRecordLeftAfterAFailedRemoval(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, _, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 1}, capacity)
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := firstName(st)
	c.removeErr = map[int64]error{1: errors.New("api is down")}
	done := &scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name}}}
	if err := s.Scale(ctx, done); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	if _, ok := st.recs[name]; !ok {
		t.Fatal("the record went away though the registration was not removed")
	}
	clients := map[string]RegistrationClient{"o/r": c}

	retryLeftovers(ctx, st, []*Scaler{s}, clients, now.Add(leftoverMinAge), leftoverMinAge, discard)
	if _, ok := st.recs[name]; !ok {
		t.Fatal("the record went away though removing the registration failed again")
	}

	c.removeErr = nil
	retryLeftovers(ctx, st, []*Scaler{s}, clients, now.Add(leftoverMinAge), leftoverMinAge, discard)
	if _, ok := st.recs[name]; ok {
		t.Fatal("the record is still there after the retry")
	}
	if len(c.removed) != 1 || c.removed[0] != 1 {
		t.Fatalf("removed=%v, want runner 1", c.removed)
	}
}

func TestRetryKeepsRecordsOfRunnersInUseOrStarting(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, _, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, capacity)
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	tracked := firstName(st)
	fresh := state.Runner{Name: "pumi-a-fresh", Repository: "o/r", ScaleSet: "a", RunnerID: 50, CreatedAt: now}
	if err := st.Put(fresh); err != nil {
		t.Fatal(err)
	}
	clients := map[string]RegistrationClient{"o/r": c}

	retryLeftovers(ctx, st, []*Scaler{s}, clients, now.Add(time.Hour), leftoverMinAge, discard)
	if _, ok := st.recs[tracked]; !ok {
		t.Fatal("the record of a runner in use was removed")
	}
	if _, ok := st.recs[fresh.Name]; ok {
		t.Fatal("an untracked old record was kept")
	}

	if err := st.Put(fresh); err != nil {
		t.Fatal(err)
	}
	retryLeftovers(ctx, st, []*Scaler{s}, clients, now.Add(leftoverMinAge-time.Second), leftoverMinAge, discard)
	if _, ok := st.recs[fresh.Name]; !ok {
		t.Fatal("a record newer than the minimum age was removed")
	}
	if len(c.removed) != 1 || c.removed[0] != 50 {
		t.Fatalf("removed=%v, want only runner 50", c.removed)
	}
}

func TestRetryLeftoverEdgeCases(t *testing.T) {
	st := &fakeStore{recs: map[string]state.Runner{}}
	c := &fakeClient{removeErr: map[int64]error{8: scaleset.RunnerNotFoundError}}
	for _, r := range []state.Runner{
		{Name: "pumi-a-gone", Repository: "O/R", ScaleSet: "a", RunnerID: 8},
		{Name: "pumi-a-noid", Repository: "o/r", ScaleSet: "a"},
		{Name: "pumi-x-other", Repository: "o/removed", ScaleSet: "x", RunnerID: 9},
		{Name: "pumi-a-future", Repository: "o/r", ScaleSet: "a", CreatedAt: time.Now().Add(time.Hour)},
	} {
		if err := st.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	retryLeftovers(context.Background(), st, nil, map[string]RegistrationClient{"o/r": c}, time.Now(), 0, discard)
	if len(st.recs) != 0 {
		t.Fatalf("records=%v, want none", st.recs)
	}
	if len(c.removed) != 0 {
		t.Fatalf("removed=%v", c.removed)
	}
}

func TestRetryRemovesRecordsOfThePreviousNaming(t *testing.T) {
	capacity := NewCapacity(3)
	target := config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}
	s, c, _, st := newTestScaler(t, target, capacity)
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	current := firstName(st)
	old := state.Runner{Name: "pumi-a-" + target.ID() + "-0a1b2c3d", Repository: "o/r", ScaleSet: "a", RunnerID: 60, CreatedAt: now.Add(-time.Hour)}
	if err := st.Put(old); err != nil {
		t.Fatal(err)
	}

	retryLeftovers(ctx, st, []*Scaler{s}, map[string]RegistrationClient{"o/r": c}, now.Add(leftoverMinAge), leftoverMinAge, discard)
	if _, ok := st.recs[old.Name]; ok {
		t.Fatal("the record of a runner with the previous name was kept")
	}
	if _, ok := st.recs[current]; !ok {
		t.Fatalf("the record of the running runner %q was removed", current)
	}
	if len(c.removed) != 1 || c.removed[0] != 60 {
		t.Fatalf("removed=%v, want only runner 60", c.removed)
	}
}
