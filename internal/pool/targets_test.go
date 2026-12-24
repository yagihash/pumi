package pool

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	// onPrepare, if set, runs at the start of each prepare; an error it returns fails the prepare.
	onPrepare func(ctx context.Context, t config.Target) error
	// reconcile makes serve reconcile, as the real one does.
	reconcile bool
	// gone holds, by repository, a channel that is closed when the scale set of the target served is gone on GitHub.
	gone map[string]chan struct{}
}

func newFakeHooks(t *testing.T) *fakeHooks {
	return &fakeHooks{
		t: t, cap: NewCapacity(10), rt: newFakeRuntime(), store: &fakeStore{recs: map[string]state.Runner{}},
		failing: map[string]bool{}, serving: map[string]bool{}, gone: map[string]chan struct{}{},
	}
}

// loseScaleSet makes the target of repository stop being served by itself, as when its scale set is gone on GitHub.
func (f *fakeHooks) loseScaleSet(repository string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.gone[repository])
}

func (f *fakeHooks) prepare(ctx context.Context, t config.Target) (*targetRun, error) {
	f.mu.Lock()
	onPrepare := f.onPrepare
	f.mu.Unlock()
	if onPrepare != nil {
		if err := onPrepare(ctx, t); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	if f.failing[t.Repository] {
		f.mu.Unlock()
		return nil, errors.New("cannot make the scale set")
	}
	f.prepared = append(f.prepared, t.Repository)
	f.serving[t.Repository] = true
	f.gone[t.Repository] = make(chan struct{})
	f.mu.Unlock()
	s, _ := newSharedScaler(f.t, t, f.cap, f.rt, f.store)
	s.Reconcile(ctx) // starts the min_idle runners here, so that the test need not wait for serve
	return &targetRun{t: t, scaler: s, log: discardLog()}, nil
}

func (f *fakeHooks) serve(ctx context.Context, r *targetRun, lost func()) {
	f.mu.Lock()
	gone := f.gone[r.t.Repository]
	f.mu.Unlock()
	serveWith(ctx, lost, func(ctx context.Context) bool {
		select {
		case <-ctx.Done():
			return false
		case <-gone:
			return true
		}
	}, func(ctx context.Context) {
		// The container list is looked at often here, so that a runner that is gone is noticed during the test.
		for ctx.Err() == nil {
			if f.reconcile {
				r.scaler.Reconcile(ctx)
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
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

// A target of the configuration that cannot be started does not keep the others from being served, and is started
// once it can be.
func TestFailedTargetOfTheConfigurationIsTriedAgain(t *testing.T) {
	h := newFakeHooks(t)
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}
	b := config.Target{Repository: "o/b", ScaleSet: "pumi-small", MaxRunners: 1}
	c := config.Target{Repository: "o/c", ScaleSet: "pumi-small", MaxRunners: 1}
	log, buf := jsonLog()
	m := &Manager{cfg: &config.Config{Targets: []config.Target{a, b, c}}, log: log}
	m.targets = newTargetSet(h, log)
	ctx := t.Context()
	defer m.targets.stopAll(ctx)

	h.failing["o/b"] = true
	m.startTargets(ctx, ctx)
	if got, want := sortedKeys(m.targets), []string{"o/a/pumi-small", "o/c/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v: the targets beside the failed one", got, want)
	}
	if !strings.Contains(buf.String(), `"level":"ERROR","msg":"start target; trying again shortly","repository":"o/b"`) {
		t.Fatalf("log lacks the failed start:\n%s", buf.String())
	}

	// While it keeps failing, the tries go on.
	loopCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.keepTargets(ctx, loopCtx, time.Millisecond, 5*time.Millisecond)
	}()
	defer func() {
		stop()
		<-done
	}()
	waitFor(t, "the failed target to be tried again", func() bool {
		return strings.Contains(buf.String(), `"msg":"start target; trying again","repository":"o/b"`)
	})

	h.mu.Lock()
	h.failing["o/b"] = false
	h.mu.Unlock()
	waitFor(t, "the target to be served once it can be started", func() bool { return m.targets.has(targetKey(b)) })
	if got, want := sortedKeys(m.targets), []string{"o/a/pumi-small", "o/b/pumi-small", "o/c/pumi-small"}; !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v", got, want)
	}
	h.mu.Lock()
	prepared := slices.Clone(h.prepared)
	h.mu.Unlock()
	if want := []string{"o/a", "o/c", "o/b"}; !slices.Equal(prepared, want) {
		t.Fatalf("prepared %v, want %v: the served targets must not be prepared again", prepared, want)
	}
}

// waitFor waits until ok holds, and fails the test when it does not within a few seconds.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestKeepTargetsEndsWhenDraining(t *testing.T) {
	h := newFakeHooks(t)
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}
	m := &Manager{cfg: &config.Config{Targets: []config.Target{a}}, log: discardLog()}
	m.targets = newTargetSet(h, discardLog())
	for _, failing := range []bool{true, false} {
		h.mu.Lock()
		h.failing["o/a"] = failing
		h.mu.Unlock()
		if !failing {
			if err := m.targets.add(t.Context(), t.Context(), a); err != nil {
				t.Fatal(err)
			}
			defer m.targets.stopAll(t.Context())
		}
		loopCtx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.keepTargets(t.Context(), loopCtx, time.Hour, time.Hour)
		}()
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("the loop went on after pumi was told to stop (a target not served: %v)", failing)
		}
	}
}

// A target whose scale set is gone on GitHub is stopped, its runners are removed, and it is started anew (which makes
// the scale set again), while the other targets are served as before.
func TestTargetWhoseScaleSetIsGoneIsStartedAnew(t *testing.T) {
	h := newFakeHooks(t)
	static := config.Target{Repository: "o/static", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 2}
	auto := config.Target{Repository: "o/auto", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 2}
	other := config.Target{Repository: "o/other", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 2}
	log, buf := jsonLog()
	m := &Manager{cfg: &config.Config{Targets: []config.Target{static, other}}, log: log}
	m.targets = newTargetSet(h, log)
	ctx := t.Context()
	defer m.targets.stopAll(ctx)
	m.targets.apply(ctx, []config.Target{static, other, auto})
	before := map[string]*targetRun{}
	for _, r := range m.targets.list() {
		before[r.t.Repository] = r
	}
	runnersBefore, _ := h.rt.List(ctx, static.ID())

	loopCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.keepTargets(ctx, loopCtx, time.Millisecond, 5*time.Millisecond)
	}()
	defer func() {
		stop()
		<-done
	}()

	// A target of the configuration and an auto target lose their scale sets.
	for _, lost := range []config.Target{static, auto} {
		h.loseScaleSet(lost.Repository)
		waitFor(t, "the target "+lost.Repository+" to be started anew", func() bool {
			for _, r := range m.targets.list() {
				if r.t.Repository == lost.Repository {
					return r != before[lost.Repository]
				}
			}
			return false
		})
	}
	h.mu.Lock()
	prepared, retired, serving := slices.Clone(h.prepared), slices.Clone(h.retired), h.serving["o/static"] && h.serving["o/auto"] && h.serving["o/other"]
	h.mu.Unlock()
	if want := []string{"o/static", "o/other", "o/auto", "o/static", "o/auto"}; !slices.Equal(prepared, want) {
		t.Fatalf("prepared %v, want %v: only the targets that lost their scale sets are made again", prepared, want)
	}
	if len(retired) != 0 || !serving {
		t.Fatalf("retired %v, all served: %v; want the targets served again and none retired (its scale set is not to be deleted)", retired, serving)
	}
	for _, r := range m.targets.list() {
		if r.t.Repository == "o/other" && r != before["o/other"] {
			t.Fatal("a target that kept its scale set was started anew")
		}
	}
	// The runners of the scale set that is gone are removed, and the target has new ones.
	runnersAfter, _ := h.rt.List(ctx, static.ID())
	if len(runnersBefore) != 1 || len(runnersAfter) != 1 || runnersAfter[0] == runnersBefore[0] {
		t.Fatalf("runners of o/static: before %v, after %v; want the old one removed and a new one started", runnersBefore, runnersAfter)
	}
	if h.cap.Used() != 3 {
		t.Fatalf("shared cap used %d, want 3: the slots of the removed runners were given back", h.cap.Used())
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Fatalf("errors were logged:\n%s", buf.String())
	}
}

// A target of the configuration that cannot be started anew is tried again like one that failed on start.
func TestTargetThatCannotBeStartedAnewIsTriedAgain(t *testing.T) {
	h := newFakeHooks(t)
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}
	log, buf := jsonLog()
	m := &Manager{cfg: &config.Config{Targets: []config.Target{a}}, log: log}
	m.targets = newTargetSet(h, log)
	ctx := t.Context()
	defer m.targets.stopAll(ctx)
	m.startTargets(ctx, ctx)

	loopCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.keepTargets(ctx, loopCtx, time.Millisecond, 5*time.Millisecond)
	}()
	defer func() {
		stop()
		<-done
	}()

	h.mu.Lock()
	h.failing["o/a"] = true
	h.mu.Unlock()
	h.loseScaleSet("o/a")
	waitFor(t, "the tries to start the target anew", func() bool {
		return strings.Contains(buf.String(), `"msg":"start target anew; trying again later"`) &&
			strings.Contains(buf.String(), `"msg":"start target; trying again","repository":"o/a"`)
	})
	if m.targets.has(targetKey(a)) {
		t.Fatal("the target is served although it could not be started")
	}
	h.mu.Lock()
	h.failing["o/a"] = false
	h.mu.Unlock()
	waitFor(t, "the target to be served again", func() bool { return m.targets.has(targetKey(a)) })
}

// Two loops start targets. A target that both want at once is started by one of them only.
func TestTargetSetStartsATargetOnce(t *testing.T) {
	h := newFakeHooks(t)
	s := newTargetSet(h, discardLog())
	ctx := t.Context()
	defer s.stopAll(ctx)
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	h.onPrepare = func(context.Context, config.Target) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := s.add(ctx, ctx, a); err != nil {
				t.Error(err)
			}
		})
	}
	<-entered
	// The other one must be waiting for the first, not making the target ready beside it.
	select {
	case <-entered:
		t.Fatal("the target was made ready twice at once")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	h.mu.Lock()
	prepared := slices.Clone(h.prepared)
	h.mu.Unlock()
	if !slices.Equal(prepared, []string{"o/a"}) {
		t.Fatalf("prepared %v, want the target once", prepared)
	}
}

// Making a target ready ends when pumi is told to stop: a slow answer of GitHub must not hold up the drain.
func TestTargetSetStopsMakingATargetReadyWhenDraining(t *testing.T) {
	h := newFakeHooks(t)
	s := newTargetSet(h, discardLog())
	ctx := t.Context()
	a := config.Target{Repository: "o/a", ScaleSet: "pumi-small", MaxRunners: 1}
	entered := make(chan struct{})
	h.onPrepare = func(ctx context.Context, _ config.Target) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	stop, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.add(ctx, stop, a) }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("add = %v, want the cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("making the target ready went on after pumi was told to stop")
	}
	if len(s.keys()) != 0 {
		t.Fatalf("served %v, want nothing", s.keys())
	}
}
