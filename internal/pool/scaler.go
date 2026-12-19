// Package pool runs the runner scale sets: one listener per target, runner containers started on demand (and a few waiting,
// min_idle), each used for one job and then removed, under one cap for all targets.
package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/podman"
	"github.com/yagihash/pumi/internal/state"
)

// RegistrationClient is the part of *scaleset.Client that the scaler uses.
type RegistrationClient interface {
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// JobAcquirer is the part of the message session that acquires jobs.
type JobAcquirer interface {
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

// Runtime is where the runner containers run.
type Runtime interface {
	Start(ctx context.Context, s podman.Spec) error
	Remove(ctx context.Context, names ...string) error
	List(ctx context.Context, scaleSet string) ([]string, error)
}

// Store records the runners, for the cleanup after a crash.
type Store interface {
	Put(r state.Runner) error
	Delete(name string) error
}

// vanishGrace is how long a runner may be missing from the VM's container list before it is taken as gone. A container is
// listed as soon as `podman run` returns, so this only covers a list taken while the runner was being started.
const vanishGrace = 90 * time.Second

type runnerInfo struct {
	id      int
	busy    bool
	started time.Time
}

// Scaler keeps the runners of one target. It implements listener.Scaler.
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
}

var _ listener.Scaler = (*Scaler)(nil)

// NewScaler returns the scaler of target, whose scale set is scaleSetID.
func NewScaler(target config.Target, runner config.Runner, scaleSetID int, client RegistrationClient, rt Runtime, store Store, capacity *Capacity, log *slog.Logger) *Scaler {
	return &Scaler{
		target: target, runner: runner, scaleSetID: scaleSetID,
		client: client, rt: rt, store: store, capacity: capacity, log: log,
		now:     time.Now,
		runners: map[string]*runnerInfo{},
	}
}

// SetAcquirer sets the message session to acquire jobs with. A new session is made when the listener restarts.
func (s *Scaler) SetAcquirer(a JobAcquirer) {
	s.mu.Lock()
	s.acquirer = a
	s.mu.Unlock()
}

// cleanupTimeout bounds the removal of a runner outside of Shutdown. The removal must not stop when the caller's context
// is cancelled (a listener that restarts), or the runner would be left behind; but it must not hang either.
const cleanupTimeout = time.Minute

func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// Scale handles one message of the scale set. An error makes the listener stop (and the caller restart it), and the
// message is delivered again; so only a failure that a retry can fix is returned. Starting runners is not: a runner that
// could not start is retried by Reconcile.
func (s *Scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		return nil
	}
	// Acquire first, so that the jobs are ours as early as possible. Acquiring a job again (a message delivered again) is a no-op.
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
		s.log.Info("job started", "runner", j.RunnerName, "repository", j.RepositoryName, "workflow_ref", j.JobWorkflowRef, "job", j.JobDisplayName, "run_id", j.WorkflowRunID, "event", j.EventName)
	}
	if len(msg.JobCompletedMessages) > 0 {
		cctx, cancel := cleanupContext(ctx)
		for _, j := range msg.JobCompletedMessages {
			s.log.Info("job completed", "runner", j.RunnerName, "result", j.Result, "job", j.JobDisplayName, "run_id", j.WorkflowRunID)
			// The ephemeral runner removes its own registration when its job ends, but the message can come before it
			// has, and the container is killed here: remove the registration too (one that is gone already is fine).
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

// desiredLocked is how many runners the target wants now: the jobs assigned to it, plus the idle ones, up to its cap.
func (s *Scaler) desiredLocked() int {
	return min(s.target.MaxRunners, s.target.MinIdle+s.assigned)
}

// ensure brings the runners to what the target wants: it retires idle runners over that, and starts runners up to it, or
// until the shared cap is reached.
func (s *Scaler) ensure(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shrinkLocked(ctx)
	for len(s.runners) < s.desiredLocked() {
		if ctx.Err() != nil {
			return
		}
		if !s.capacity.TryAcquire() {
			s.log.Debug("shared cap reached; waiting for a free slot", "have", len(s.runners), "want", s.desiredLocked())
			return
		}
		if err := s.startLocked(ctx); err != nil {
			// Not Release: that would wake the other targets, and a failure that hits them too would loop between them.
			s.capacity.Abandon()
			s.log.Error("start runner", "error", err)
			return
		}
	}
}

// shrinkLocked retires idle runners while the target has more than it wants (jobs were cancelled before a runner took
// them), so that their slots of the shared cap go to other targets. The registration is removed first: GitHub refuses
// that for a runner that was just given a job, and such a runner is kept, as busy.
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
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24+)
	return hex.EncodeToString(b)
}

func (s *Scaler) startLocked(ctx context.Context) error {
	name := "pumi-" + s.target.ScaleSet + "-" + randomSuffix()
	jit, err := s.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, s.scaleSetID)
	if err != nil {
		return fmt.Errorf("generate JIT config: %w", err)
	}
	id := 0
	if jit.Runner != nil {
		id = jit.Runner.ID
	}
	// Record first: if pumi dies between here and the end, the next start removes what is left.
	if err := s.store.Put(state.Runner{Name: name, Repository: s.target.Repository, ScaleSet: s.target.ScaleSet, RunnerID: id}); err != nil {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		s.removeRegistration(cctx, name, id)
		return fmt.Errorf("record runner: %w", err)
	}
	spec := podman.Spec{
		Name: name, ScaleSet: s.target.ScaleSet, Image: s.runner.Image,
		Memory: s.runner.Memory, CPUs: s.runner.CPUs, PidsLimit: s.runner.PidsLimit, Extra: s.runner.ExtraPodmanArgs,
		JITConfig: jit.EncodedJITConfig,
	}
	if err := s.rt.Start(ctx, spec); err != nil {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		// `podman run` may have created the container before failing.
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
	s.runners[name] = &runnerInfo{id: id, started: s.now()}
	s.log.Info("runner started", "runner", name, "runner_id", id, "runners", len(s.runners), "shared_used", s.capacity.Used())
	return nil
}

func registrationGone(err error) bool {
	return errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.RunnerNotFoundError)
}

// removeRegistration removes the registration of the runner, and reports whether it is gone (or there was none). When it
// is not, the runner's record must be kept, so that the sweep at the next start tries again.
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

// retireLocked stops tracking the runner name and removes its container (and its registration when removeReg). A runner
// that is not tracked is left alone: the message was delivered again, or the runner is not ours. ctx bounds the removal;
// the caller makes it outlive its own cancellation (cleanupContext) where that is needed.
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

// Reconcile compares the runners with the containers in the VM: a runner whose container is gone (it exited without a
// job-completed message, or crashed) is forgotten and its registration removed; a container that is not tracked is removed.
// Then it brings the runners to what the target wants, which also retries runners that failed to start and takes slots
// that other targets freed.
func (s *Scaler) Reconcile(ctx context.Context) {
	names, err := s.rt.List(ctx, s.target.ScaleSet)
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

// Shutdown removes every runner of the target: containers and registrations. Jobs that are running are cut off. It stops
// at ctx's deadline: what is left then (records kept) is removed by the sweep at the next start. The containers are
// removed in one `podman rm`, which stops them in parallel, and the registrations in parallel too, so that the time does
// not grow with the number of runners.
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

// Counts returns the idle and busy runners.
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
