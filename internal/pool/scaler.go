package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/podman"
	"github.com/yagihash/pumi/internal/state"
)

type RegistrationClient interface {
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

type JobAcquirer interface {
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

type Runtime interface {
	Start(ctx context.Context, s podman.Spec) error
	Remove(ctx context.Context, names ...string) error
	List(ctx context.Context, target string) ([]string, error)
}

type Store interface {
	Put(r state.Runner) error
	Delete(name string) error
}

const vanishGrace = 90 * time.Second

type runnerInfo struct {
	id      int
	busy    bool
	started time.Time
}

type Scaler struct {
	target     config.Target
	runner     config.Runner
	scaleSetID int
	client     RegistrationClient
	rt         Runtime
	store      Store
	capacity   *Capacity
	log        *slog.Logger
	now        func() time.Time

	mu       sync.Mutex
	acquirer JobAcquirer
	runners  map[string]*runnerInfo
	assigned int

	// The shared cap, since the last TakeStats: how many times it made the
	// target wait for a slot, and for how long in all. A wait starts when the
	// cap refuses a runner the target wants and ends when the target gets a
	// slot or no longer wants more runners.
	capDenied       int
	capWait         time.Duration
	capBlockedSince time.Time
}

var _ listener.Scaler = (*Scaler)(nil)

func NewScaler(target config.Target, runner config.Runner, scaleSetID int, client RegistrationClient, rt Runtime, store Store, capacity *Capacity, log *slog.Logger) *Scaler {
	return &Scaler{
		target: target, runner: runner, scaleSetID: scaleSetID,
		client: client, rt: rt, store: store, capacity: capacity, log: log,
		now:     time.Now,
		runners: map[string]*runnerInfo{},
	}
}

func (s *Scaler) SetAcquirer(a JobAcquirer) {
	s.mu.Lock()
	s.acquirer = a
	s.mu.Unlock()
}

const cleanupTimeout = time.Minute

func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

func (s *Scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		return nil
	}
	if len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, j := range msg.JobAvailableMessages {
			ids = append(ids, j.RunnerRequestID)
		}
		s.mu.Lock()
		a := s.acquirer
		s.mu.Unlock()
		if a == nil {
			return errors.New("no message session to acquire jobs with")
		}
		if _, err := a.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquire jobs: %w", err)
		}
	}

	s.mu.Lock()
	for _, j := range msg.JobStartedMessages {
		if r, ok := s.runners[j.RunnerName]; ok {
			r.busy = true
		}
		s.log.Info("job started", "runner", j.RunnerName, "workflow_ref", j.JobWorkflowRef, "job", j.JobDisplayName, "run_id", j.WorkflowRunID, "event", j.EventName)
	}
	if len(msg.JobCompletedMessages) > 0 {
		cctx, cancel := cleanupContext(ctx)
		for _, j := range msg.JobCompletedMessages {
			s.log.Info("job completed", "runner", j.RunnerName, "result", j.Result, "job", j.JobDisplayName, "run_id", j.WorkflowRunID)
			s.retireLocked(cctx, j.RunnerName, true)
		}
		cancel()
	}
	if msg.Statistics != nil {
		s.assigned = msg.Statistics.TotalAssignedJobs
	}
	s.mu.Unlock()

	s.ensure(ctx)
	return nil
}

func (s *Scaler) desiredLocked() int {
	return min(s.target.MaxRunners, s.target.MinIdle+s.assigned)
}

func (s *Scaler) ensure(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shrinkLocked(ctx)
	for len(s.runners) < s.desiredLocked() {
		if ctx.Err() != nil {
			return
		}
		if !s.capacity.TryAcquire() {
			if s.capBlockedSince.IsZero() {
				s.capDenied++
				s.capBlockedSince = s.now()
			}
			s.log.Debug("shared cap reached; waiting for a free slot", "have", len(s.runners), "want", s.desiredLocked())
			return
		}
		s.endCapWaitLocked()
		if err := s.startLocked(ctx); err != nil {
			s.capacity.Abandon()
			s.log.Error("start runner", "error", err)
			return
		}
	}
	s.endCapWaitLocked()
}

func (s *Scaler) endCapWaitLocked() {
	if s.capBlockedSince.IsZero() {
		return
	}
	s.capWait += s.now().Sub(s.capBlockedSince)
	s.capBlockedSince = time.Time{}
}

func (s *Scaler) shrinkLocked(ctx context.Context) {
	extra := len(s.runners) - s.desiredLocked()
	if extra <= 0 {
		return
	}
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	for name, r := range s.runners {
		if extra == 0 {
			return
		}
		if r.busy {
			continue
		}
		if r.id != 0 {
			err := s.client.RemoveRunner(cctx, int64(r.id))
			if errors.Is(err, scaleset.JobStillRunningError) {
				s.log.Info("idle runner got a job; keeping it", "runner", name)
				r.busy = true
				continue
			}
			if err != nil && !registrationGone(err) {
				s.log.Warn("remove registration of an idle runner", "runner", name, "runner_id", r.id, "error", err)
				continue
			}
		}
		s.log.Info("retiring an idle runner over what the target wants", "runner", name, "want", s.desiredLocked())
		s.retireLocked(cctx, name, false)
		extra--
	}
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Scaler) startLocked(ctx context.Context) error {
	name := "pumi-" + s.target.ScaleSet + "-" + s.target.ID() + "-" + randomSuffix()
	begin := s.now()
	jit, err := s.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, s.scaleSetID)
	if err != nil {
		return fmt.Errorf("generate JIT config: %w", err)
	}
	jitDone := s.now()
	id := 0
	if jit.Runner != nil {
		id = jit.Runner.ID
	}
	if err := s.store.Put(state.Runner{Name: name, Repository: s.target.Repository, ScaleSet: s.target.ScaleSet, RunnerID: id, CreatedAt: s.now()}); err != nil {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		s.removeRegistration(cctx, name, id)
		return fmt.Errorf("record runner: %w", err)
	}
	spec := podman.Spec{
		Name: name, Target: s.target.ID(), ScaleSet: s.target.ScaleSet, Repository: s.target.Repository, Image: s.runner.Image,
		Memory: s.runner.Memory, CPUs: s.runner.CPUs, PidsLimit: s.runner.PidsLimit, Extra: s.runner.ExtraPodmanArgs,
		JITConfig: jit.EncodedJITConfig,
	}
	podmanBegin := s.now()
	if err := s.rt.Start(ctx, spec); err != nil {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		if rerr := s.rt.Remove(cctx, name); rerr != nil {
			s.log.Warn("remove container after a failed start", "runner", name, "error", rerr)
		}
		if s.removeRegistration(cctx, name, id) {
			if derr := s.store.Delete(name); derr != nil {
				s.log.Warn("delete runner record", "runner", name, "error", derr)
			}
		}
		return fmt.Errorf("start container: %w", err)
	}
	end := s.now()
	s.runners[name] = &runnerInfo{id: id, started: end}
	s.log.Info("runner started", "runner", name, "runner_id", id, "runners", len(s.runners), "shared_used", s.capacity.Used(),
		"startup_ms", end.Sub(begin).Milliseconds(), "jit_ms", jitDone.Sub(begin).Milliseconds(), "podman_run_ms", end.Sub(podmanBegin).Milliseconds())
	return nil
}

func registrationGone(err error) bool {
	return errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.RunnerNotFoundError)
}

func (s *Scaler) removeRegistration(ctx context.Context, name string, id int) bool {
	if id == 0 {
		return true
	}
	err := s.client.RemoveRunner(ctx, int64(id))
	if err != nil && !registrationGone(err) {
		s.log.Warn("remove runner registration", "runner", name, "runner_id", id, "error", err)
		return false
	}
	return true
}

func (s *Scaler) retireLocked(ctx context.Context, name string, removeReg bool) {
	r, ok := s.runners[name]
	if !ok {
		return
	}
	delete(s.runners, name)
	s.capacity.Release()
	if err := s.rt.Remove(ctx, name); err != nil {
		s.log.Warn("remove container", "runner", name, "error", err)
	}
	if !removeReg || s.removeRegistration(ctx, name, r.id) {
		if err := s.store.Delete(name); err != nil {
			s.log.Warn("delete runner record", "runner", name, "error", err)
		}
	}
	s.log.Info("runner removed", "runner", name, "busy", r.busy, "runners", len(s.runners), "shared_used", s.capacity.Used())
}

func (s *Scaler) Reconcile(ctx context.Context) {
	names, err := s.rt.List(ctx, s.target.ID())
	if err != nil {
		s.log.Warn("list containers", "error", err)
	} else {
		present := make(map[string]bool, len(names))
		for _, n := range names {
			present[n] = true
		}
		cctx, cancel := cleanupContext(ctx)
		s.mu.Lock()
		now := s.now()
		for name, r := range s.runners {
			if !present[name] && now.Sub(r.started) > vanishGrace {
				s.log.Info("runner container is gone", "runner", name, "busy", r.busy)
				s.retireLocked(cctx, name, true)
			}
		}
		var stray []string
		for _, n := range names {
			if _, ok := s.runners[n]; !ok {
				stray = append(stray, n)
			}
		}
		s.mu.Unlock()
		if len(stray) > 0 {
			s.log.Info("removing untracked containers", "names", stray)
			if err := s.rt.Remove(cctx, stray...); err != nil {
				s.log.Warn("remove untracked containers", "error", err)
			}
		}
		cancel()
	}
	s.ensure(ctx)
}

func (s *Scaler) Shutdown(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.runners) == 0 {
		return
	}
	names := make([]string, 0, len(s.runners))
	for name := range s.runners {
		names = append(names, name)
	}
	if err := s.rt.Remove(ctx, names...); err != nil {
		s.log.Warn("remove containers", "error", err)
	}
	gone := make([]bool, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		id := s.runners[name].id
		wg.Go(func() { gone[i] = s.removeRegistration(ctx, name, id) })
	}
	wg.Wait()
	left := 0
	for i, name := range names {
		delete(s.runners, name)
		s.capacity.Release()
		if !gone[i] {
			left++
			continue
		}
		if err := s.store.Delete(name); err != nil {
			s.log.Warn("delete runner record", "runner", name, "error", err)
		}
	}
	s.log.Info("runners removed", "removed", len(names)-left, "left_for_next_start", left)
}

func (s *Scaler) owns(r state.Runner) bool {
	return strings.EqualFold(r.Repository, s.target.Repository) && r.ScaleSet == s.target.ScaleSet
}

func (s *Scaler) tracks(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.runners[name]
	return ok
}

func (s *Scaler) Counts() (idle, busy int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runners {
		if r.busy {
			busy++
		} else {
			idle++
		}
	}
	return idle, busy
}

// Stats is what a target looked like when TakeStats was called, and what the
// shared cap did to it since the call before.
type Stats struct {
	Idle, Busy int
	// Assigned is TotalAssignedJobs of the last statistics GitHub sent.
	Assigned int
	// Want is the number of runners the target wants: MinIdle + Assigned,
	// within the target's MaxRunners.
	Want int
	// OverTargetMax is how many runners the target's MaxRunners kept it from
	// wanting.
	OverTargetMax int
	// CapDenied counts the waits for a slot of the shared cap that began, and
	// CapWait is how long the target waited for one in all. A wait that goes
	// on counts in CapWait of every TakeStats, but in CapDenied only once.
	CapDenied int
	CapWait   time.Duration
}

// TakeStats returns the stats of the target and starts counting CapDenied and
// CapWait again from zero.
func (s *Scaler) TakeStats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{
		Assigned:      s.assigned,
		Want:          s.desiredLocked(),
		OverTargetMax: max(0, s.target.MinIdle+s.assigned-s.target.MaxRunners),
		CapDenied:     s.capDenied,
		CapWait:       s.capWait,
	}
	for _, r := range s.runners {
		if r.busy {
			st.Busy++
		} else {
			st.Idle++
		}
	}
	if !s.capBlockedSince.IsZero() {
		now := s.now()
		st.CapWait += now.Sub(s.capBlockedSince)
		s.capBlockedSince = now
	}
	s.capDenied = 0
	s.capWait = 0
	return st
}
