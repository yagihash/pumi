package pool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

// logBuffer is a log the drains may write to while a test reads it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func logTo(s *Scaler) *logBuffer {
	b := &logBuffer{}
	s.log = slog.New(slog.NewJSONHandler(b, nil))
	return b
}

func completed(name string, assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}},
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned},
	}
}

// blockWait makes the runners wait until release is closed, then exit by themselves.
func blockWait(rt *fakeRuntime) (release func()) {
	ch := make(chan struct{})
	rt.mu.Lock()
	rt.wait = func(ctx context.Context, name string) (bool, error) {
		select {
		case <-ch:
			rt.exit(name)
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	rt.mu.Unlock()
	return sync.OnceFunc(func() { close(ch) })
}

func onlyRunner(t *testing.T, rt *fakeRuntime) string {
	t.Helper()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.containers) != 1 {
		t.Fatalf("containers=%v, want one", rt.containers)
	}
	for n := range rt.containers {
		return n
	}
	return ""
}

func TestCompletedRunnerExitsByItself(t *testing.T) {
	capacity := NewCapacity(2)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	log := logTo(s)
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	if rt.has(name) || len(st.recs) != 0 || len(c.removed) != 1 || capacity.Used() != 0 {
		t.Fatalf("containers=%v records=%v removed=%v used=%d", rt.containers, st.recs, c.removed, capacity.Used())
	}
	out := log.String()
	if !strings.Contains(out, `"msg":"runner removed"`) || !strings.Contains(out, `"exit":"exited"`) || !strings.Contains(out, `"retire_ms":`) {
		t.Fatalf("log lacks the removal of the runner that exited: %s", out)
	}
	if strings.Contains(out, `"level":"WARN"`) {
		t.Fatalf("warned about a runner that exited in time: %s", out)
	}
}

func TestCompletedRunnerThatDoesNotExitIsRemovedByForce(t *testing.T) {
	capacity := NewCapacity(2)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	log := logTo(s)
	rt.wait = func(context.Context, string) (bool, error) { return false, nil }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	if rt.has(name) || len(st.recs) != 0 || len(c.removed) != 1 || capacity.Used() != 0 {
		t.Fatalf("containers=%v records=%v removed=%v used=%d", rt.containers, st.recs, c.removed, capacity.Used())
	}
	out := log.String()
	if !strings.Contains(out, `"level":"WARN","msg":"runner did not exit in time; removing it by force"`) || !strings.Contains(out, `"exit":"forced"`) {
		t.Fatalf("log lacks the forced removal: %s", out)
	}
}

func TestRunnersStartWhileOneExits(t *testing.T) {
	capacity := NewCapacity(2)
	s, _, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 5}, capacity)
	release := blockWait(rt)
	defer release()
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)

	// Scale does not wait for the runner to exit, and the runner keeps its slot meanwhile: of the two jobs, one gets
	// the free slot.
	if err := s.Scale(ctx, completed(name, 2)); err != nil {
		t.Fatal(err)
	}
	if idle, _ := s.Counts(); idle != 1 || capacity.Used() != 2 || !rt.has(name) {
		t.Fatalf("idle=%d used=%d exiting container there=%v, want one new runner beside the exiting one", idle, capacity.Used(), rt.has(name))
	}
	if st := s.TakeStats(); st.Exiting != 1 {
		t.Fatalf("stats=%+v, want one exiting", st)
	}
	retryLeftovers(ctx, st, []*Scaler{s}, nil, time.Now(), 0, discardLog())
	if _, ok := st.recs[name]; !ok {
		t.Fatal("the retry removed the record of the exiting runner")
	}

	release()
	s.drains.Wait()
	if capacity.Used() != 1 {
		t.Fatalf("used=%d, want the slot of the exited runner back", capacity.Used())
	}
	s.Reconcile(ctx)
	if idle, _ := s.Counts(); idle != 2 || capacity.Used() != 2 {
		t.Fatalf("idle=%d used=%d, want the second job's runner on the freed slot", idle, capacity.Used())
	}
}

func TestReconcileLeavesExitingAndRemovedRunners(t *testing.T) {
	capacity := NewCapacity(2)
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	log := logTo(s)
	now := time.Now()
	s.now = func() time.Time { return now }
	release := blockWait(rt)
	defer release()
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}

	s.Reconcile(ctx)
	if !rt.has(name) || strings.Contains(log.String(), "removing untracked containers") {
		t.Fatalf("reconcile took the exiting runner for an untracked container: %s", log.String())
	}

	release()
	s.drains.Wait()
	// A list taken before the removal still holds the container.
	rt.mu.Lock()
	rt.containers[name] = true
	rt.removed = nil
	rt.mu.Unlock()
	s.Reconcile(ctx)
	if strings.Contains(log.String(), "removing untracked containers") || len(rt.removed) != 0 {
		t.Fatalf("reconcile took a runner just removed for an untracked container: removed=%v log=%s", rt.removed, log.String())
	}

	// Long after, a container of that name is a stray.
	now = now.Add(goneMemory + time.Second)
	s.Reconcile(ctx)
	if rt.has(name) || !strings.Contains(log.String(), "removing untracked containers") {
		t.Fatalf("a stray container was left: %v", rt.containers)
	}
}

func TestShutdownDoesNotWaitForExitingRunners(t *testing.T) {
	capacity := NewCapacity(2)
	s, c, rt, st := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	log := logTo(s)
	release := blockWait(rt)
	defer release()
	ctx := context.Background()
	if err := s.Scale(ctx, stats(2)); err != nil {
		t.Fatal(err)
	}
	var name string
	for n := range rt.containers {
		name = n
		break
	}
	if err := s.Scale(ctx, completed(name, 1)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		s.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown waited for the exiting runner")
	}
	if len(rt.containers) != 0 || len(st.recs) != 0 || len(c.removed) != 2 || capacity.Used() != 0 {
		t.Fatalf("containers=%v records=%v removed=%v used=%d", rt.containers, st.recs, c.removed, capacity.Used())
	}
	if !strings.Contains(log.String(), `"exit":"stopped"`) {
		t.Fatalf("log lacks the stopped wait: %s", log.String())
	}

	// A job that completes after the shutdown began is removed at once.
	s.mu.Lock()
	s.runners["late"] = &runnerInfo{id: 9}
	s.mu.Unlock()
	capacity.TryAcquire()
	rt.mu.Lock()
	rt.containers["late"] = true
	rt.mu.Unlock()
	if err := s.Scale(ctx, completed("late", 0)); err != nil {
		t.Fatal(err)
	}
	if rt.has("late") || capacity.Used() != 0 {
		t.Fatalf("the late runner was not removed at once: containers=%v used=%d", rt.containers, capacity.Used())
	}
}

func TestFailedWaitIsTriedAgain(t *testing.T) {
	capacity := NewCapacity(2)
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	log := logTo(s)
	s.waitRetry = time.Millisecond
	var mu sync.Mutex
	calls := 0
	rt.wait = func(_ context.Context, name string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls < 3 {
			return false, errors.New("incus agent is not running")
		}
		rt.exit(name)
		return true, nil
	}
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	if calls != 3 || !strings.Contains(log.String(), `"exit":"exited"`) || strings.Contains(log.String(), `"level":"WARN"`) {
		t.Fatalf("calls=%d log=%s, want the runner to exit after two failed waits", calls, log.String())
	}
}

func TestWaitThatKeepsFailingEndsInForce(t *testing.T) {
	capacity := NewCapacity(2)
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	log := logTo(s)
	s.exitTimeout = 50 * time.Millisecond
	s.waitRetry = 5 * time.Millisecond
	rt.wait = func(context.Context, string) (bool, error) { return false, errors.New("incus agent is not running") }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	if rt.has(name) || capacity.Used() != 0 || !strings.Contains(log.String(), "cannot wait for the runner to exit") || !strings.Contains(log.String(), `"exit":"forced"`) {
		t.Fatalf("containers=%v used=%d log=%s", rt.containers, capacity.Used(), log.String())
	}
}

func TestReconcileRemovesContainerThatFailedToBeRemoved(t *testing.T) {
	capacity := NewCapacity(2)
	s, _, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 2}, capacity)
	rt.wait = func(context.Context, string) (bool, error) { return false, nil }
	ctx := context.Background()
	if err := s.Scale(ctx, stats(1)); err != nil {
		t.Fatal(err)
	}
	name := onlyRunner(t, rt)
	rt.mu.Lock()
	rt.failRemove = true
	rt.mu.Unlock()
	if err := s.Scale(ctx, completed(name, 0)); err != nil {
		t.Fatal(err)
	}
	s.drains.Wait()
	rt.failRemove = false
	s.Reconcile(ctx)
	if rt.has(name) {
		t.Fatal("reconcile left the container that pumi failed to remove")
	}
}
