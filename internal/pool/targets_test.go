package pool

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/github"
	"github.com/yagihash/pumi/internal/state"
)

// fakeHooks serves targets with real scalers on a fake runtime, and records what happens to them.
type fakeHooks struct {
	t     *testing.T
	cap   *Capacity
	rt    *fakeRuntime
	store *fakeStore

	mu       sync.Mutex
	failing  map[string]bool
	serving  map[string]bool
	prepared []string
	retired  []string
}

func newFakeHooks(t *testing.T) *fakeHooks {
	return &fakeHooks{
		t: t, cap: NewCapacity(10), rt: newFakeRuntime(), store: &fakeStore{recs: map[string]state.Runner{}},
		failing: map[string]bool{}, serving: map[string]bool{},
	}
}

func (f *fakeHooks) prepare(ctx context.Context, t config.Target) (*targetRun, error) {
	f.mu.Lock()
	if f.failing[t.Repository] {
		f.mu.Unlock()
		return nil, errors.New("cannot make the scale set")
	}
	f.prepared = append(f.prepared, t.Repository)
	f.serving[t.Repository] = true
	f.mu.Unlock()
	s, _ := newSharedScaler(f.t, t, f.cap, f.rt, f.store)
	s.Reconcile(ctx) // starts the min_idle runners here, so that the test need not wait for serve
	return &targetRun{t: t, scaler: s, log: discardLog()}, nil
}

func (f *fakeHooks) serve(ctx context.Context, r *targetRun) {
	<-ctx.Done()
	f.mu.Lock()
	f.serving[r.t.Repository] = false
	f.mu.Unlock()
}

func (f *fakeHooks) retire(_ context.Context, r *targetRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, r.t.Repository)
}

func (f *fakeHooks) containersOf(t config.Target) int {
	names, _ := f.rt.List(context.Background(), t.ID())
	return len(names)
}

func sortedKeys(s *targetSet) []string {
	k := s.keys()
	slices.Sort(k)
	return k
}

func TestTargetSetAddAndRemoveWhileRunning(t *testing.T) {
	h := newFakeHooks(t)
	s := newTargetSet(h, discardLog())
	ctx := t.Context()
	static := config.Target{Repository: "o/static", ScaleSet: "pumi-small", MaxRunners: 1}
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 2}
	b := config.Target{Repository: "o/b", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 2}

	s.apply(ctx, []config.Target{static, a})
	if got, want := sortedKeys(s), []string{"o/a/pumi-small", "o/static/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v", got, want)
	}
	if h.containersOf(a) != 1 {
		t.Fatalf("o/a has %d containers, want its min_idle 1", h.containersOf(a))
	}

	// o/b is added and o/a removed, without stopping the others.
	s.apply(ctx, []config.Target{static, b})
	if got, want := sortedKeys(s), []string{"o/b/pumi-small", "o/static/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v", got, want)
	}
	h.mu.Lock()
	servingA, servingStatic, retired, prepared := h.serving["o/a"], h.serving["o/static"], slices.Clone(h.retired), slices.Clone(h.prepared)
	h.mu.Unlock()
	if servingA || !servingStatic {
		t.Fatalf("serving o/a=%v o/static=%v, want o/a stopped and o/static kept", servingA, servingStatic)
	}
	if h.containersOf(a) != 0 || h.containersOf(b) != 1 {
		t.Fatalf("containers: o/a %d, o/b %d; want the runners of o/a removed", h.containersOf(a), h.containersOf(b))
	}
	if !slices.Equal(retired, []string{"o/a"}) {
		t.Fatalf("retired %v, want [o/a]", retired)
	}
	if !slices.Equal(prepared, []string{"o/static", "o/a", "o/b"}) {
		t.Fatalf("prepared %v: a target kept must not be prepared again", prepared)
	}
	if h.cap.Used() != 1 {
		t.Fatalf("shared cap used %d, want 1 (the runner of o/a released)", h.cap.Used())
	}

	// pumi stops: the runners are removed, the targets are not retired.
	s.stopAll(ctx)
	if len(s.keys()) != 0 || h.containersOf(b) != 0 || len(h.retired) != 1 {
		t.Fatalf("after stopAll: served %v, containers of o/b %d, retired %v", s.keys(), h.containersOf(b), h.retired)
	}
}

func TestTargetSetRetriesFailedStart(t *testing.T) {
	h := newFakeHooks(t)
	s := newTargetSet(h, discardLog())
	ctx := t.Context()
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}
	h.failing["o/a"] = true
	s.apply(ctx, []config.Target{a})
	if len(s.keys()) != 0 {
		t.Fatalf("served %v after a failed start", s.keys())
	}
	h.mu.Lock()
	h.failing["o/a"] = false
	h.mu.Unlock()
	s.apply(ctx, []config.Target{a})
	if !s.has(targetKey(a)) {
		t.Fatal("the target is not served after the next apply")
	}
	s.stopAll(ctx)
}

// The whole refresh: the installation's repositories and their policies decide the targets served.
func TestRefreshFollowsInstallation(t *testing.T) {
	h := newFakeHooks(t)
	s := newTargetSet(h, discardLog())
	ctx := t.Context()
	cfg := autoConfig()
	inst := &fakeInstallation{
		repos:    []github.Repository{{FullName: "o/a", Private: true}, {FullName: "o/pub"}},
		policies: map[string]string{"o/pub": github.ApprovalAllExternalContributors},
	}
	approved := unread()
	refresh := func() {
		t.Helper()
		auto, err := autoTargets(ctx, cfg, inst, approved, discardLog())
		if err != nil {
			t.Fatal(err)
		}
		s.apply(ctx, append(slices.Clone(cfg.Targets), auto...))
	}

	refresh()
	if got, want := sortedKeys(s), []string{"o/a/pumi-small", "o/pub/pumi-small", "o/static/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v", got, want)
	}

	// The policy of o/pub is loosened, o/a is removed from the installation, o/new is added.
	inst.mu.Lock()
	inst.policies["o/pub"] = "first_time_contributors"
	inst.repos = []github.Repository{{FullName: "o/pub"}, {FullName: "o/new", Private: true}}
	inst.mu.Unlock()
	refresh()
	if got, want := sortedKeys(s), []string{"o/new/pumi-small", "o/static/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v", got, want)
	}
	h.mu.Lock()
	retired := slices.Sorted(slices.Values(h.retired))
	h.mu.Unlock()
	if want := []string{"o/a", "o/pub"}; !slices.Equal(retired, want) {
		t.Fatalf("retired %v, want %v", retired, want)
	}

	// A failed listing keeps what is served.
	inst.mu.Lock()
	inst.listErr = errors.New("boom")
	inst.mu.Unlock()
	if _, err := autoTargets(ctx, cfg, inst, approved, discardLog()); err == nil {
		t.Fatal("no error from a failed listing")
	}
	if len(s.keys()) != 2 {
		t.Fatalf("served %v after a failed listing", s.keys())
	}
	s.stopAll(ctx)
}

func TestTargetSetApplyStopsWhenDraining(t *testing.T) {
	h := newFakeHooks(t)
	s := newTargetSet(h, discardLog())
	ctx := t.Context()
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}
	b := config.Target{Repository: "o/b", ScaleSet: "pumi-small", MaxRunners: 1}
	s.apply(ctx, []config.Target{a})

	stop, cancel := context.WithCancel(ctx)
	cancel()
	s.applyUntil(ctx, stop, []config.Target{b})
	if got, want := sortedKeys(s), []string{"o/a/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v: a drain must not start or remove targets", got, want)
	}
	// The targets started before keep being served on ctx.
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.serving["o/a"] {
		t.Fatal("o/a stopped being served")
	}
}
