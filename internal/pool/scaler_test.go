package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/podman"
	"github.com/yagihash/pumi/internal/state"
)

type fakeClient struct {
	mu        sync.Mutex
	nextID    int
	removed   []int64
	removeErr map[int64]error
	// onJIT, if set, runs before a JIT configuration is made; an error it returns fails the request.
	onJIT func(ctx context.Context) error
	// onRemove, if set, sees the context of each removal of a registration.
	onRemove func(ctx context.Context)
}

func (f *fakeClient) GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	onJIT := f.onJIT
	f.mu.Unlock()
	if onJIT != nil {
		if err := onJIT(ctx); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: f.nextID, Name: s.Name},
		EncodedJITConfig: "jit-" + s.Name,
	}, nil
}

func (f *fakeClient) RemoveRunner(ctx context.Context, id int64) error {
	f.mu.Lock()
	onRemove := f.onRemove
	f.mu.Unlock()
	if onRemove != nil {
		onRemove(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.removeErr[id]; err != nil {
		return err
	}
	f.removed = append(f.removed, id)
	return nil
}

type fakeRuntime struct {
	mu          sync.Mutex
	containers  map[string]bool
	targets     map[string]string
	failStart   bool
	failList    bool
	failRemove  bool
	removeCalls int
	removed     []string
	pulled      []string
	// images holds the image each container started from.
	images map[string]string
	// digest is the digest of the image a pull brings; pullErr and digestErr make Pull and Digest fail.
	digest      string
	moreDigests []string
	pullErr     error
	digestErr   error
	// busy holds the names of the containers whose runner runs a job; busyErr makes Busy fail.
	busy      []string
	busyErr   error
	busyCalls int
	tagged    [][2]string
	// wait, if set, decides how a runner exits. By default, it exits at once.
	wait func(ctx context.Context, name string) (bool, error)
	// usage, if set, tells what a container used. By default, it cannot be read.
	usage func(ctx context.Context, name string) (podman.Usage, error)
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{containers: map[string]bool{}, targets: map[string]string{}, images: map[string]string{}}
}

func (f *fakeRuntime) Start(_ context.Context, s podman.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStart {
		return errors.New("boom")
	}
	f.containers[s.Name] = true
	f.targets[s.Name] = s.Target
	f.images[s.Name] = s.Image
	return nil
}

func (f *fakeRuntime) Remove(_ context.Context, names ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls++
	if f.failRemove {
		return errors.New("boom")
	}
	for _, n := range names {
		delete(f.containers, n)
	}
	f.removed = append(f.removed, names...)
	return nil
}

func (f *fakeRuntime) Wait(ctx context.Context, name string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	wait := f.wait
	f.mu.Unlock()
	if wait != nil {
		return wait(ctx, name)
	}
	f.exit(name)
	return true, nil
}

func (f *fakeRuntime) Usage(ctx context.Context, name string) (podman.Usage, error) {
	f.mu.Lock()
	usage := f.usage
	f.mu.Unlock()
	if usage != nil {
		return usage(ctx, name)
	}
	return podman.Usage{}, errors.New("no such container")
}

// exit makes the container name exit by itself (it was started with --rm).
func (f *fakeRuntime) exit(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
}

func (f *fakeRuntime) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[name]
}

// add puts a container that no scaler started into the VM, with the label of target ("" for none). The runners of a test
// may be exiting meanwhile, so it takes the lock.
func (f *fakeRuntime) add(name, target string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[name] = true
	if target != "" {
		f.targets[name] = target
	}
}

func (f *fakeRuntime) List(_ context.Context, target string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList {
		return nil, errors.New("boom")
	}
	var out []string
	for n := range f.containers {
		if target == "" || f.targets[n] == target {
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *fakeRuntime) Busy(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busyCalls++
	return f.busy, f.busyErr
}

func (f *fakeRuntime) RemoveAll(ctx context.Context) ([]string, error) {
	names, err := f.List(ctx, "")
	if err != nil {
		return nil, err
	}
	return names, f.Remove(ctx, names...)
}

func (f *fakeRuntime) Pull(_ context.Context, image string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, image)
	return f.pullErr
}

func (f *fakeRuntime) Digests(_ context.Context, _, _ string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.digestErr != nil {
		return nil, f.digestErr
	}
	return append([]string{f.digest}, f.moreDigests...), nil
}

func (f *fakeRuntime) Tag(_ context.Context, image, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagged = append(f.tagged, [2]string{image, tag})
	return nil
}

type fakeStore struct {
	mu   sync.Mutex
	recs map[string]state.Runner
}

func (f *fakeStore) Put(r state.Runner) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs[r.Name] = r
	return nil
}

func (f *fakeStore) Delete(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.recs, name)
	return nil
}

func (f *fakeStore) List() ([]state.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]state.Runner, 0, len(f.recs))
	for _, r := range f.recs {
		out = append(out, r)
	}
	return out, nil
}

type fakeAcquirer struct{ ids []int64 }

func (f *fakeAcquirer) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	f.ids = append(f.ids, ids...)
	return ids, nil
}

func newTestScaler(t *testing.T, target config.Target, capacity *Capacity) (*Scaler, *fakeClient, *fakeRuntime, *fakeStore) {
	t.Helper()
	rt := newFakeRuntime()
	st := &fakeStore{recs: map[string]state.Runner{}}
	s, c := newSharedScaler(t, target, capacity, rt, st)
	return s, c, rt, st
}

func newSharedScaler(t *testing.T, target config.Target, capacity *Capacity, rt *fakeRuntime, st *fakeStore) (*Scaler, *fakeClient) {
	t.Helper()
	c := &fakeClient{}
	s := NewScaler(target, config.Runner{Image: "img", PidsLimit: 10}, 7, c, rt, st, capacity, discardLog())
	s.SetAcquirer(&fakeAcquirer{})
	return s, c
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func stats(assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
}

func TestScaleUpToAssignedPlusIdleWithinCaps(t *testing.T) {
	capacity := NewCapacity(10)
	s, _, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 3}, capacity)
	ctx := context.Background()

	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	if idle, busy := s.Counts(); idle != 1 || busy != 0 {
		t.Fatalf("idle=%d busy=%d, want 1 idle", idle, busy)
	}
	if err := s.Scale(ctx, stats(5)); err != nil {
		t.Fatal(err)
	}
	if idle, _ := s.Counts(); idle != 3 {
		t.Fatalf("idle=%d, want the target cap 3", idle)
	}
	if len(rt.containers) != 3 || len(st.recs) != 3 || capacity.Used() != 3 {
		t.Fatalf("containers=%d records=%d used=%d", len(rt.containers), len(st.recs), capacity.Used())
	}
}

func TestSharedCapAndJobLifecycle(t *testing.T) {
	capacity := NewCapacity(2)
	a, cA, rtA, stA := newTestScaler(t, config.Target{Repository: "o/a", ScaleSet: "a", MaxRunners: 5}, capacity)
	b, _, _, _ := newTestScaler(t, config.Target{Repository: "o/b", ScaleSet: "b", MaxRunners: 5}, capacity)
	ctx := context.Background()

	if err := a.Scale(ctx, stats(2)); err != nil {
		t.Fatal(err)
	}
	if err := b.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	if idle, _ := b.Counts(); idle != 0 {
		t.Fatalf("b started %d runners over the shared cap", idle)
	}

	var name string
	for n := range rtA.containers {
		name = n
		break
	}
	started := &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name}}}
	if err := a.Scale(ctx, started); err != nil {
		t.Fatal(err)
	}
	if _, busy := a.Counts(); busy != 1 {
		t.Fatalf("busy=%d, want 1", busy)
	}

	done := &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}},
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := a.Scale(ctx, done); err != nil {
		t.Fatal(err)
	}
	a.drains.Wait()
	if rtA.containers[name] || stA.recs[name].Name != "" {
		t.Fatal("the runner of the completed job was not removed")
	}
	if len(cA.removed) != 1 {
		t.Fatalf("the registration of the completed job's runner was not removed: %v", cA.removed)
	}
	b.Reconcile(ctx)
	if idle, _ := b.Counts(); idle != 1 {
		t.Fatalf("b has %d runners, want 1 after a slot was freed", idle)
	}
	if capacity.Used() != 2 {
		t.Fatalf("used=%d", capacity.Used())
	}
}

func TestAcquireJobs(t *testing.T) {
	s, _, _, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 1}, NewCapacity(1))
	acq := &fakeAcquirer{}
	s.SetAcquirer(acq)
	msg := &scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 11}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 12}},
	}}
	if err := s.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(acq.ids) != 2 || acq.ids[0] != 11 || acq.ids[1] != 12 {
		t.Fatalf("acquired %v", acq.ids)
	}
}

func TestFailedStartReleasesSlotAndCleansUp(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, capacity)
	rt.failStart = true
	changed := capacity.Changed()
	if err := s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatalf("a failed start must not stop the listener: %v", err)
	}
	if capacity.Used() != 0 || len(st.recs) != 0 || len(c.removed) != 1 {
		t.Fatalf("used=%d records=%d removed=%v", capacity.Used(), len(st.recs), c.removed)
	}
	select {
	case <-changed:
		t.Fatal("a failed start signalled Changed")
	default:
	}
	rt.failStart = false
	s.Reconcile(context.Background())
	if idle, _ := s.Counts(); idle != 1 {
		t.Fatalf("reconcile did not retry: idle=%d", idle)
	}
}

func TestReconcileForgetsVanishedAndRemovesStray(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, capacity)
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	var name string
	for n := range rt.containers {
		name = n
	}
	rt.exit(name)
	rt.add("pumi-a-stray", s.target.ID())

	s.Reconcile(ctx)
	if _, ok := st.recs[name]; !ok {
		t.Fatal("forgotten within the grace period")
	}
	if rt.containers["pumi-a-stray"] {
		t.Fatal("stray container not removed")
	}

	now = now.Add(vanishGrace + time.Second)
	s.Reconcile(ctx)
	if _, ok := st.recs[name]; ok {
		t.Fatal("vanished runner still recorded")
	}
	if len(c.removed) != 1 {
		t.Fatalf("registration not removed: %v", c.removed)
	}
	if idle, _ := s.Counts(); idle != 1 || capacity.Used() != 1 {
		t.Fatalf("not replaced: idle=%d used=%d", idle, capacity.Used())
	}
}

// heldList is a runtime whose first List returns only when release is closed; listed is closed once it has read the
// containers.
type heldList struct {
	*fakeRuntime
	once            sync.Once
	listed, release chan struct{}
}

func (f *heldList) List(ctx context.Context, target string) ([]string, error) {
	names, err := f.fakeRuntime.List(ctx, target)
	f.once.Do(func() {
		close(f.listed)
		<-f.release
	})
	return names, err
}

// A list taken before a runner started does not hold its container. However long Reconcile waited between taking the
// list and reading it, it must not take that runner for one whose container is gone.
func TestReconcileKeepsRunnerStartedAfterTheList(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, capacity)
	var clock sync.Mutex
	now := time.Now()
	s.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return now
	}
	held := &heldList{fakeRuntime: rt, listed: make(chan struct{}), release: make(chan struct{})}
	s.rt = held
	ctx := context.Background()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Reconcile(ctx)
	}()
	<-held.listed
	// The list holds no container. A message of the listener now starts the runner.
	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	// Reconcile reads the list only after more than vanishGrace, as when it waits for the lock.
	clock.Lock()
	now = now.Add(vanishGrace + time.Second)
	clock.Unlock()
	close(held.release)
	<-done

	c.mu.Lock()
	removed := slices.Clone(c.removed)
	c.mu.Unlock()
	st.mu.Lock()
	_, recorded := st.recs[name]
	st.mu.Unlock()
	if !rt.has(name) || len(removed) != 0 || !recorded {
		t.Fatalf("reconcile removed a runner that started after the list was taken: container=%v registrations removed=%v recorded=%v",
			rt.has(name), removed, recorded)
	}
	if idle, _ := s.Counts(); idle != 1 || capacity.Used() != 1 {
		t.Fatalf("idle=%d used=%d, want the one runner kept", idle, capacity.Used())
	}
}

func TestShutdownRemovesEverything(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 2, MaxRunners: 2}, capacity)
	if err := s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	rt.removeCalls = 0
	s.Shutdown(context.Background())
	if len(rt.containers) != 0 || len(st.recs) != 0 || capacity.Used() != 0 || len(c.removed) != 2 {
		t.Fatalf("containers=%d records=%d used=%d removed=%v", len(rt.containers), len(st.recs), capacity.Used(), c.removed)
	}
	if rt.removeCalls != 1 {
		t.Fatalf("containers removed in %d calls, want one", rt.removeCalls)
	}
}

func TestShutdownKeepsRecordWhenRegistrationRemains(t *testing.T) {
	capacity := NewCapacity(3)
	s, c, _, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 2, MaxRunners: 2}, capacity)
	if err := s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	c.removeErr = map[int64]error{1: context.DeadlineExceeded}
	s.Shutdown(context.Background())
	if len(st.recs) != 1 || st.recs[firstName(st)].RunnerID != 1 {
		t.Fatalf("records=%v, want only runner 1's, for the sweep", st.recs)
	}
	if capacity.Used() != 0 {
		t.Fatalf("used=%d", capacity.Used())
	}
}

func firstName(st *fakeStore) string {
	for n := range st.recs {
		return n
	}
	return ""
}

func TestScaleDownRetiresIdleRunners(t *testing.T) {
	capacity := NewCapacity(10)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 5}, capacity)
	ctx := context.Background()
	if err := s.Scale(ctx, stats(3)); err != nil {
		t.Fatal(err)
	}
	var busyName string
	for n := range rt.containers {
		busyName = n
		break
	}
	started := &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: busyName}}}
	if err := s.Scale(ctx, started); err != nil {
		t.Fatal(err)
	}
	changed := capacity.Changed()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	if idle, busy := s.Counts(); idle != 0 || busy != 1 {
		t.Fatalf("idle=%d busy=%d, want only the busy runner", idle, busy)
	}
	if !rt.containers[busyName] || len(rt.containers) != 1 || len(st.recs) != 1 || capacity.Used() != 1 || len(c.removed) != 2 {
		t.Fatalf("containers=%v records=%d used=%d removed=%v", rt.containers, len(st.recs), capacity.Used(), c.removed)
	}
	select {
	case <-changed:
	default:
		t.Fatal("freed slots did not wake the other targets")
	}
}

func TestScaleDownKeepsRunnerThatGotAJob(t *testing.T) {
	capacity := NewCapacity(10)
	s, c, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 5}, capacity)
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	c.removeErr = map[int64]error{1: fmt.Errorf("remove: %w", scaleset.JobStillRunningError)}
	if err := s.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	if idle, busy := s.Counts(); idle != 0 || busy != 1 || len(rt.containers) != 1 {
		t.Fatalf("idle=%d busy=%d containers=%d, want the runner kept as busy", idle, busy, len(rt.containers))
	}
}

func TestSameScaleSetInTwoRepositories(t *testing.T) {
	capacity := NewCapacity(10)
	rt := newFakeRuntime()
	st := &fakeStore{recs: map[string]state.Runner{}}
	ta := config.Target{Repository: "o/a", ScaleSet: "gate", MinIdle: 1, MaxRunners: 1}
	tb := config.Target{Repository: "o/b", ScaleSet: "gate", MinIdle: 1, MaxRunners: 1}
	a, _ := newSharedScaler(t, ta, capacity, rt, st)
	b, cB := newSharedScaler(t, tb, capacity, rt, st)
	now := time.Now()
	a.now = func() time.Time { return now }
	b.now = func() time.Time { return now }
	ctx := context.Background()

	if err := a.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	if err := b.Scale(ctx, stats(0)); err != nil {
		t.Fatal(err)
	}
	if len(rt.containers) != 2 || len(st.recs) != 2 {
		t.Fatalf("containers=%v records=%d", rt.containers, len(st.recs))
	}
	var nameA, nameB string
	for n, id := range rt.targets {
		switch id {
		case ta.ID():
			nameA = n
		case tb.ID():
			nameB = n
		}
	}
	if nameA == "" || nameB == "" {
		t.Fatalf("containers not labelled with their target: %v", rt.targets)
	}
	for n, id := range map[string]string{nameA: ta.ID(), nameB: tb.ID()} {
		want := regexp.MustCompile(`^gate-` + id + `-[0-9a-f]{8}$`)
		if len(n) > 64 || !want.MatchString(n) {
			t.Errorf("runner name %q, want gate-%s-<8 hex digits>", n, id)
		}
	}
	if st.recs[nameA].Repository != "o/a" || st.recs[nameB].Repository != "o/b" {
		t.Fatalf("records = %v", st.recs)
	}

	now = now.Add(vanishGrace + time.Second)
	a.Reconcile(ctx)
	b.Reconcile(ctx)
	if !rt.containers[nameA] || !rt.containers[nameB] {
		t.Fatalf("reconcile removed the other target's container: %v", rt.containers)
	}
	if len(st.recs) != 2 {
		t.Fatalf("reconcile removed a record: %v", st.recs)
	}

	delete(rt.containers, nameA)
	a.Reconcile(ctx)
	if !rt.containers[nameB] || st.recs[nameB].Name == "" || len(cB.removed) != 0 {
		t.Fatalf("a's reconcile touched b's runner: containers=%v records=%v removed=%v", rt.containers, st.recs, cB.removed)
	}
	if idleB, _ := b.Counts(); idleB != 1 {
		t.Fatalf("b has %d runners", idleB)
	}

	a.Shutdown(ctx)
	if !rt.containers[nameB] || st.recs[nameB].Name == "" {
		t.Fatalf("a's shutdown touched b's runner: containers=%v records=%v", rt.containers, st.recs)
	}
}

func TestSweepRemovesRunnersOfTheOldNaming(t *testing.T) {
	rt := newFakeRuntime()
	st := &fakeStore{recs: map[string]state.Runner{}}
	// pumi-<scale_set>-<random>, pumi-<scale_set>-<ID>-<random> and the current <scale_set>-<ID>-<random>:
	// sweep goes by label and record, not by name, so all of them go.
	rt.add("pumi-gate-0a1b2c3d", "")
	rt.add("pumi-gate-1234abcd-0a1b2c3d", "1234abcd")
	rt.add("gate-1234abcd-4e5f6a7b", "1234abcd")
	st.recs["pumi-gate-0a1b2c3d"] = state.Runner{Name: "pumi-gate-0a1b2c3d", Repository: "O/A", ScaleSet: "gate", RunnerID: 3}
	st.recs["pumi-gate-1234abcd-0a1b2c3d"] = state.Runner{Name: "pumi-gate-1234abcd-0a1b2c3d", Repository: "o/b", ScaleSet: "gate", RunnerID: 4}
	st.recs["gate-1234abcd-4e5f6a7b"] = state.Runner{Name: "gate-1234abcd-4e5f6a7b", Repository: "o/b", ScaleSet: "gate", RunnerID: 5}
	ca, cb := &fakeClient{}, &fakeClient{}
	m := &Manager{rt: rt, store: st, log: discardLog()}

	if err := m.sweep(context.Background(), map[string]RegistrationClient{"o/a": ca, "o/b": cb}); err != nil {
		t.Fatal(err)
	}

	if len(rt.containers) != 0 || len(st.recs) != 0 {
		t.Fatalf("left behind: containers=%v records=%v", rt.containers, st.recs)
	}
	slices.Sort(cb.removed)
	if len(ca.removed) != 1 || ca.removed[0] != 3 || !slices.Equal(cb.removed, []int64{4, 5}) {
		t.Fatalf("registrations removed: a=%v b=%v", ca.removed, cb.removed)
	}
}

func TestSweepFailsWhenContainersCannotBeRemoved(t *testing.T) {
	rt := newFakeRuntime()
	rt.failList = true
	m := &Manager{rt: rt, store: &fakeStore{recs: map[string]state.Runner{}}, log: discardLog()}
	if err := m.sweep(context.Background(), nil); err == nil {
		t.Fatal("sweep succeeded although the containers left behind could not be listed")
	}
}

// The registrations an earlier run left are removed one by one before pumi serves anything: each request has a time of
// its own, so that one GitHub does not answer for does not hold up the start.
func TestSweepBoundsEachRegistration(t *testing.T) {
	rt := newFakeRuntime()
	st := &fakeStore{recs: map[string]state.Runner{"gate-1234abcd-4e5f6a7b": {Name: "gate-1234abcd-4e5f6a7b", Repository: "o/a", ScaleSet: "gate", RunnerID: 5}}}
	c := &fakeClient{}
	var left time.Duration
	c.onRemove = func(ctx context.Context) {
		if d, ok := ctx.Deadline(); ok {
			left = time.Until(d)
		}
	}
	m := &Manager{rt: rt, store: st, log: discardLog()}
	if err := m.sweep(context.Background(), map[string]RegistrationClient{"o/a": c}); err != nil {
		t.Fatal(err)
	}
	if left <= 0 || left > cleanupTimeout {
		t.Fatalf("the removal of a registration may take %v, want up to %v", left, cleanupTimeout)
	}
	if len(st.recs) != 0 || !slices.Equal(c.removed, []int64{5}) {
		t.Fatalf("records=%v removed=%v", st.recs, c.removed)
	}
}

// The scaler holds its lock while it asks for the JIT configuration of a runner: it gives up on a request GitHub does
// not answer, gives the slot of the shared cap back, and the next reconcile starts the runner.
func TestStartGivesUpOnAJITConfigurationThatDoesNotCome(t *testing.T) {
	capacity := NewCapacity(1)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}, capacity)
	log := logTo(s)
	var left time.Duration
	c.onJIT = func(ctx context.Context) error {
		if d, ok := ctx.Deadline(); ok {
			left = time.Until(d)
		}
		return context.DeadlineExceeded
	}
	ctx := context.Background()
	s.Reconcile(ctx)
	if left <= 0 || left > jitTimeout {
		t.Fatalf("the request for the JIT configuration may take %v, want up to %v", left, jitTimeout)
	}
	if capacity.Used() != 0 || len(rt.containers) != 0 || len(st.recs) != 0 {
		t.Fatalf("used=%d containers=%v records=%v, want nothing kept of the runner that did not start", capacity.Used(), rt.containers, st.recs)
	}
	if !strings.Contains(log.String(), `"level":"ERROR","msg":"start runner","error":"generate JIT config: context deadline exceeded"`) {
		t.Fatalf("log:\n%s", log.String())
	}

	c.mu.Lock()
	c.onJIT = nil
	c.mu.Unlock()
	s.Reconcile(ctx)
	if idle, _ := s.Counts(); idle != 1 || capacity.Used() != 1 {
		t.Fatalf("idle=%d used=%d, want the runner started by the next reconcile", idle, capacity.Used())
	}
}

func (f *fakeRuntime) Ready(context.Context) error { return nil }
