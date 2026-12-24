package pool

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/github"
)

// The loops of Run end before the drain begins: the pass over the leftover records must not wait for a scaler that is
// held up by the Runner VM.
func TestLeftoverPassDoesNotWaitForAHeldScaler(t *testing.T) {
	s, c, _, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, NewCapacity(1))
	s.Reconcile(t.Context())
	before, _ := st.List()
	if len(before) != 1 {
		t.Fatalf("%d records, want 1", len(before))
	}
	s.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		retryLeftovers(t.Context(), st, []*Scaler{s}, map[string]RegistrationClient{"o/r": c}, time.Now().Add(2*leftoverMinAge), leftoverMinAge, discardLog())
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the pass waits for the scaler")
	}
	s.mu.Unlock()
	<-done
	if after, _ := st.List(); len(after) != 1 {
		t.Fatal("the record of a runner whose scaler was held up is gone; it must be left for the next pass")
	}
}

// A target whose scale set is gone when pumi drains is not started anew, but its runners are still looked after.
func TestDrainNoticesTheEndOfARunnerOfALostTarget(t *testing.T) {
	h := newFakeHooks(t)
	h.reconcile = true
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 1}
	m := &Manager{cfg: &config.Config{Targets: []config.Target{a}}, log: discardLog()}
	m.targets = newTargetSet(h, discardLog())
	ctx := t.Context()
	defer m.targets.stopAll(ctx)
	m.startTargets(ctx, ctx)
	r := m.targets.list()[0]
	name := onlyRunner(t, h.rt)
	if err := r.scaler.Scale(ctx, &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name}}}); err != nil {
		t.Fatal(err)
	}
	r.scaler.mu.Lock()
	r.scaler.runners[name].started = time.Now().Add(-2 * vanishGrace)
	r.scaler.mu.Unlock()

	loopCtx, stop := context.WithCancel(ctx)
	stop()
	h.loseScaleSet("o/a")
	waitFor(t, "the target to be lost", r.ended.Load)
	m.keepTargets(ctx, loopCtx, time.Millisecond, 5*time.Millisecond)
	time.AfterFunc(50*time.Millisecond, func() { h.rt.exit(name) })
	if !drainAll(ctx, m.targets.scalers(), 20*time.Second, 5*time.Millisecond, discardLog()) {
		t.Fatalf("the drain waited its whole time; %d runners pending", r.scaler.Pending())
	}
}

func TestRemovalContextIsCutShortByTheStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopCtx, stop := context.WithCancel(t.Context())
		begin := time.Now()
		rctx, cancel := removalContext(t.Context(), stopCtx)
		defer cancel()
		time.Sleep(10 * time.Second)
		stop()
		<-rctx.Done()
		if d := time.Since(begin); d != 10*time.Second+stopGrace {
			t.Errorf("done after %v, want stopGrace after the stop", d)
		}

		begin = time.Now()
		rctx, cancel = removalContext(t.Context(), t.Context())
		defer cancel()
		<-rctx.Done()
		if d := time.Since(begin); d != shutdownTimeout {
			t.Errorf("done after %v without a stop, want %v", d, shutdownTimeout)
		}
	})
}

func TestServeSaysThatTheTargetIsLostAndGoesOnReconciling(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	lost, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		serveWith(ctx, func() { close(lost) },
			func(context.Context) bool { return true },
			func(ctx context.Context) { <-ctx.Done() })
	}()
	<-lost
	select {
	case <-ended:
		t.Fatal("the reconciling ended with the listening")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	<-ended
}

// While the listing fails, the policies of the public targets are read all the same.
func TestAutoTargetsWhileTheListingFails(t *testing.T) {
	inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/loose"}, {FullName: "o/private", Private: true}, {FullName: "o/strict"}, {FullName: "o/unread"}}}
	for _, r := range []string{"o/loose", "o/strict", "o/unread"} {
		inst.set(r, github.ApprovalAllExternalContributors, nil)
	}
	m := &Manager{cfg: autoConfig(), log: discardLog()}
	approved := unread()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	approved.now = func() time.Time { return now }
	next := func(before []config.Target) []config.Target {
		return m.nextAutoTargets(t.Context(), inst, approved, before, discardLog())
	}
	check := func(got []config.Target, want ...string) {
		t.Helper()
		if names := repoNames(got); !slices.Equal(names, want) {
			t.Fatalf("targets %v, want %v", names, want)
		}
	}
	auto := next(nil)
	check(auto, "o/loose", "o/private", "o/strict", "o/unread")

	inst.mu.Lock()
	inst.listErr = errors.New("502")
	inst.mu.Unlock()
	inst.set("o/loose", "first_time_contributors", nil)
	inst.set("o/unread", "", errUnavailable)
	now = now.Add(10 * time.Minute)
	auto = next(auto)
	check(auto, "o/private", "o/strict", "o/unread")
	now = now.Add(approvalGrace)
	auto = next(auto)
	check(auto, "o/private", "o/strict")
	now = now.Add(10 * approvalGrace)
	check(next(auto), "o/private", "o/strict")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(keepUnlisted(ctx, auto, inst, approved, discardLog()), "o/private", "o/strict")
}
