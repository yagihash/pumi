package pool

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

type fakeListener struct {
	mu  sync.Mutex
	max []int
}

func (f *fakeListener) SetMaxRunners(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.max = append(f.max, n)
}

func (f *fakeListener) last() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.max) == 0 {
		return 0, false
	}
	return f.max[len(f.max)-1], true
}

// busyScaler returns a scaler with n runners, the first of them busy, and the name of the busy one.
func busyScaler(t *testing.T, n int) (*Scaler, *fakeClient, *fakeRuntime, string) {
	t.Helper()
	s, c, rt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MaxRunners: 5}, NewCapacity(10))
	ctx := context.Background()
	if err := s.Scale(ctx, stats(n)); err != nil {
		t.Fatal(err)
	}
	var busy string
	for name := range rt.containers {
		busy = name
		break
	}
	if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: busy}}}); err != nil {
		t.Fatal(err)
	}
	return s, c, rt, busy
}

func TestDrainRetiresIdleAndKeepsBusy(t *testing.T) {
	s, c, rt, busy := busyScaler(t, 3)
	l := &fakeListener{}
	s.SetListener(l)
	ctx := context.Background()

	s.Drain(ctx)
	if n, ok := l.last(); !ok || n != 0 {
		t.Fatalf("the listener was not told to take no jobs: %v", l.max)
	}
	if idle, b := s.Counts(); idle != 0 || b != 1 {
		t.Fatalf("idle=%d busy=%d, want only the busy runner", idle, b)
	}
	if !rt.has(busy) || len(rt.containers) != 1 || len(c.removed) != 2 {
		t.Fatalf("containers=%v removed registrations=%v", rt.containers, c.removed)
	}
	if s.Pending() != 1 {
		t.Fatalf("pending=%d, want 1", s.Pending())
	}

	// A listener that starts again while pumi drains takes no jobs either.
	l2 := &fakeListener{}
	s.SetListener(l2)
	if n, ok := l2.last(); !ok || n != 0 {
		t.Fatalf("a new listener was not told to take no jobs: %v", l2.max)
	}
}

func TestDrainStartsNoRunnersAndAcquiresNoJobs(t *testing.T) {
	s, _, rt, _ := busyScaler(t, 1)
	acq := &fakeAcquirer{}
	s.SetAcquirer(acq)
	ctx := context.Background()
	s.Drain(ctx)

	msg := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 21}}},
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 4},
	}
	if err := s.Scale(ctx, msg); err != nil {
		t.Fatal(err)
	}
	s.Reconcile(ctx)
	if len(acq.ids) != 0 {
		t.Fatalf("acquired %v while draining", acq.ids)
	}
	if len(rt.containers) != 1 {
		t.Fatalf("containers=%v, want no new runner while draining", rt.containers)
	}
}

func TestDrainAllEndsWhenTheBusyRunnersFinish(t *testing.T) {
	s, _, rt, busy := busyScaler(t, 2)
	b := logTo(s)
	ctx := context.Background()

	done := make(chan bool, 1)
	go func() { done <- drainAll(ctx, []*Scaler{s}, time.Minute, 5*time.Millisecond, s.log) }()
	// The drain waits while the job runs.
	select {
	case <-done:
		t.Fatal("the drain ended while a job was running")
	case <-time.After(50 * time.Millisecond):
	}
	if !rt.has(busy) {
		t.Fatal("the busy runner was removed while its job was running")
	}
	if err := s.Scale(ctx, completed(busy, 0)); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("drainAll reported runners left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not end after the job finished")
	}
	if rt.has(busy) || s.Pending() != 0 {
		t.Fatalf("containers=%v pending=%d", rt.containers, s.Pending())
	}
	for _, want := range []string{`"msg":"draining: taking no new jobs and waiting for the running ones to finish"`, `"waiting_runners":1`, `"msg":"drain finished"`} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("log lacks %s:\n%s", want, b.String())
		}
	}
}

func TestDrainAllTimesOut(t *testing.T) {
	s, _, rt, busy := busyScaler(t, 1)
	b := logTo(s)
	begin := time.Now()
	if drainAll(context.Background(), []*Scaler{s}, 50*time.Millisecond, 5*time.Millisecond, s.log) {
		t.Fatal("drainAll reported no runners left")
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("the drain took %v", d)
	}
	if !strings.Contains(b.String(), `"msg":"drain timed out; stopping the runners left"`) {
		t.Fatalf("log:\n%s", b.String())
	}
	// Shutdown then removes the runner, as before.
	s.Shutdown(context.Background())
	if rt.has(busy) {
		t.Fatal("the busy runner was not removed after the drain timed out")
	}
}

func TestDrainAllStopsAtOnceWhenTold(t *testing.T) {
	s, _, _, _ := busyScaler(t, 1)
	b := logTo(s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- drainAll(ctx, []*Scaler{s}, time.Hour, 5*time.Millisecond, s.log) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("drainAll reported no runners left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not stop when told to stop at once")
	}
	if !strings.Contains(b.String(), `"msg":"drain interrupted; stopping the runners left now"`) {
		t.Fatalf("log:\n%s", b.String())
	}
}

func TestDrainAllWithNothingRunning(t *testing.T) {
	s, _, _, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 2}, NewCapacity(2))
	if err := s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	if !drainAll(context.Background(), []*Scaler{s}, time.Hour, time.Hour, discardLog()) {
		t.Fatal("drainAll reported runners left")
	}
	if s.Pending() != 0 {
		t.Fatalf("pending=%d, want the idle runner retired", s.Pending())
	}
}

// A scaler holds its lock while it starts a runner, for as long as the Runner VM and GitHub take to answer. The drain
// keeps its time all the same.
func TestDrainAllKeepsItsTimeWhileATargetIsHeldUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func() (context.Context, context.CancelFunc, time.Duration)
		want string
	}{
		{"timed out", func() (context.Context, context.CancelFunc, time.Duration) {
			return context.Background(), func() {}, 50 * time.Millisecond
		}, `"msg":"drain timed out; stopping the runners left"`},
		{"told to stop at once", func() (context.Context, context.CancelFunc, time.Duration) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			return ctx, cancel, time.Hour
		}, `"msg":"drain interrupted; stopping the runners left now"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := busyScaler(t, 1)
			b := logTo(s)
			ctx, cancel, timeout := tc.stop()
			defer cancel()

			s.mu.Lock()
			done := make(chan bool, 1)
			go func() { done <- drainAll(ctx, []*Scaler{s}, timeout, 5*time.Millisecond, s.log) }()
			var ok, ended bool
			select {
			case ok = <-done:
				ended = true
			case <-time.After(5 * time.Second):
			}
			s.mu.Unlock()
			if !ended {
				t.Fatal("the drain waited for the target that was held up")
			}
			if ok {
				t.Fatal("drainAll reported no runners left")
			}
			if out := b.String(); !strings.Contains(out, tc.want) || !strings.Contains(out, `"held_up":"a target is still starting or removing a runner"`) {
				t.Fatalf("log:\n%s", out)
			}
		})
	}
}
