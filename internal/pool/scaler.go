package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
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
	// Wait waits up to timeout for a container to exit, and reports whether it exited (or was gone) in time.
	Wait(ctx context.Context, name string, timeout time.Duration) (bool, error)
	// Usage reads what a running container has used so far. It fails when the container has exited.
	Usage(ctx context.Context, name string) (podman.Usage, error)
	List(ctx context.Context, target string) ([]string, error)
}

// MaxRunnersSetter is the part of the listener that tells GitHub how many jobs the scale set may take.
type MaxRunnersSetter interface {
	SetMaxRunners(count int)
}

type Store interface {
	Put(r state.Runner) error
	Delete(name string) error
}

const (
	vanishGrace = 90 * time.Second

	// waitSlack is how much longer than the exit timeout pumi lets a wait take before it gives up on it.
	waitSlack = 30 * time.Second
	// usageTimeout bounds the reading of what a runner used. It takes a fraction of a second, and holds up the removal of
	// the runner, and so its slot of the shared cap: pumi rather goes without the numbers than waits longer.
	usageTimeout = 5 * time.Second
	// goneMemory is how long Reconcile takes a container of a runner just removed for one of its own: a list taken
	// before the removal may still hold it.
	goneMemory = 2 * time.Minute
	// jitTimeout bounds the request for the JIT configuration of a runner. The scaleset client tries a request again for
	// many minutes, and the scaler holds its lock meanwhile: it gives up instead, and the next reconcile tries again.
	jitTimeout = time.Minute
)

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
	// images tells the image runners start from: runner.image, or the digest verified last with runner.verify.
	images ImageSource

	exitTimeout time.Duration
	// waitRetry is how long pumi waits before it tries again a wait for a runner to exit that failed.
	waitRetry time.Duration
	// usageTimeout is how long pumi lets the reading of what a runner used take.
	usageTimeout time.Duration

	// drainCtx ends the waits of exiting runners when the scaler shuts down.
	drainCtx   context.Context
	stopDrains context.CancelFunc
	drains     sync.WaitGroup

	mu       sync.Mutex
	acquirer JobAcquirer
	runners  map[string]*runnerInfo
	assigned int
	stopping bool
	// draining is set when pumi is about to stop: the scaler takes no jobs, starts no runners and retires the idle ones,
	// and the busy ones finish their jobs.
	draining bool
	listener MaxRunnersSetter
	// shutdownCtx is the context of Shutdown, once it began.
	shutdownCtx context.Context
	// exiting holds the runners whose job completed while pumi waits for them to exit. They keep their slot of the
	// shared cap, but no longer count as runners of the target.
	exiting map[string]*runnerInfo
	// gone holds when each runner was removed lately, for goneMemory.
	gone map[string]time.Time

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
	exitTimeout := time.Duration(runner.ExitTimeoutSeconds) * time.Second
	if exitTimeout <= 0 {
		exitTimeout = config.DefaultExitTimeoutSeconds * time.Second
	}
	drainCtx, stopDrains := context.WithCancel(context.Background())
	return &Scaler{
		target: target, runner: runner, scaleSetID: scaleSetID,
		client: client, rt: rt, store: store, capacity: capacity, log: log,
		now:          time.Now,
		images:       fixedImage(runner.Image),
		exitTimeout:  exitTimeout,
		waitRetry:    5 * time.Second,
		usageTimeout: usageTimeout,
		drainCtx:     drainCtx, stopDrains: stopDrains,
		runners: map[string]*runnerInfo{},
		exiting: map[string]*runnerInfo{},
		gone:    map[string]time.Time{},
	}
}

func (s *Scaler) SetAcquirer(a JobAcquirer) {
	s.mu.Lock()
	s.acquirer = a
	s.mu.Unlock()
}

// SetListener gives the scaler the listener to tell, when pumi drains, that the scale set takes no more jobs. A listener
// set while the scaler drains is told at once.
func (s *Scaler) SetListener(l MaxRunnersSetter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listener = l
	if s.draining && l != nil {
		l.SetMaxRunners(0)
	}
}

// Drain makes the scaler stop taking jobs and starting runners, and retires its idle runners. The busy runners are left
// to finish their jobs and exit; Pending tells how many are left.
func (s *Scaler) Drain(ctx context.Context) {
	s.mu.Lock()
	s.draining = true
	if s.listener != nil {
		s.listener.SetMaxRunners(0)
	}
	s.mu.Unlock()
	s.ensure(ctx)
}

// Pending returns the number of runners that drain waits for: those with a runner (idle ones that could not be retired
// yet, and busy ones) and those that exit after their job.
func (s *Scaler) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runners) + len(s.exiting)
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
		draining := s.draining
		s.mu.Unlock()
		switch {
		case draining:
			// The jobs stay queued on GitHub for the pumi that starts next.
			s.log.Info("draining; leaving the available jobs for the next start", "jobs", len(ids))
		case a == nil:
			return errors.New("no message session to acquire jobs with")
		default:
			if _, err := a.AcquireJobs(ctx, ids); err != nil {
				return fmt.Errorf("acquire jobs: %w", err)
			}
		}
	}

	s.mu.Lock()
	for _, j := range msg.JobStartedMessages {
		if r, ok := s.runners[j.RunnerName]; ok {
			r.busy = true
		}
		s.log.Info("job started", "runner", j.RunnerName, "workflow_ref", j.JobWorkflowRef, "job", j.JobDisplayName, "run_id", j.WorkflowRunID, "event", j.EventName)
	}
	for _, j := range msg.JobCompletedMessages {
		s.log.Info("job completed", "runner", j.RunnerName, "result", j.Result, "job", j.JobDisplayName, "run_id", j.WorkflowRunID)
		s.drainLocked(ctx, j.RunnerName)
	}
	if msg.Statistics != nil {
		s.assigned = msg.Statistics.TotalAssignedJobs
	}
	s.mu.Unlock()

	s.ensure(ctx)
	return nil
}

func (s *Scaler) desiredLocked() int {
	if s.draining {
		return 0
	}
	return min(s.target.MaxRunners, s.target.MinIdle+s.assigned)
}

// Fill starts the runners the target wants and has none for yet, as far as the shared cap allows, and retires the
// idle ones over what it wants. Unlike Reconcile, it does not look at the containers in the Runner VM.
func (s *Scaler) Fill(ctx context.Context) {
	s.ensure(ctx)
}

func (s *Scaler) ensure(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shrinkLocked(ctx)
	for len(s.runners) < s.desiredLocked() {
		if ctx.Err() != nil {
			return
		}
		image, ok := s.images.Current()
		if !ok {
			// The manager logs the error of the verification; this repeats on every reconcile.
			s.log.Debug("no verified runner image; not starting runners", "have", len(s.runners), "want", s.desiredLocked())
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
		if err := s.startLocked(ctx, image); err != nil {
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

func (s *Scaler) startLocked(ctx context.Context, image string) error {
	name := s.target.ScaleSet + "-" + s.target.ID() + "-" + randomSuffix()
	begin := s.now()
	jctx, cancel := context.WithTimeout(ctx, jitTimeout)
	jit, err := s.client.GenerateJitRunnerConfig(jctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, s.scaleSetID)
	cancel()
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
		Name: name, Target: s.target.ID(), ScaleSet: s.target.ScaleSet, Repository: s.target.Repository, Image: image,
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
	s.log.Info("runner started", "runner", name, "runner_id", id, "image", image, "runners", len(s.runners), "shared_used", s.capacity.Used(),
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

// drainLocked lets the runner of a completed job exit by itself (it uploads the rest of the job's logs) and removes it
// afterwards, without making Scale wait for it. Until then, the runner keeps its slot of the shared cap.
func (s *Scaler) drainLocked(ctx context.Context, name string) {
	r, ok := s.runners[name]
	if !ok {
		return
	}
	if s.stopping {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		s.retireLocked(cctx, name, true)
		return
	}
	delete(s.runners, name)
	s.exiting[name] = r
	begin := s.now()
	s.drains.Go(func() { s.drain(name, r, begin) })
}

func (s *Scaler) drain(name string, r *runnerInfo, begin time.Time) {
	// Before the wait: what the container used is gone once it exits. The job is over, so the numbers cover all of it.
	usage := s.usageAttrs(name)
	how := s.waitExit(name)
	s.mu.Lock()
	ctx := s.shutdownCtx
	s.mu.Unlock()
	var cctx context.Context
	var cancel context.CancelFunc
	if ctx != nil {
		// pumi is stopping: the removal shares the time Shutdown has.
		cctx, cancel = context.WithCancel(ctx)
	} else {
		cctx, cancel = cleanupContext(s.drainCtx)
	}
	defer cancel()
	removed := true
	if err := s.rt.Remove(cctx, name); err != nil {
		removed = false
		s.log.Warn("remove container", "runner", name, "error", err)
	}
	if s.removeRegistration(cctx, name, r.id) {
		if err := s.store.Delete(name); err != nil {
			s.log.Warn("delete runner record", "runner", name, "error", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.exiting, name)
	now := s.now()
	if removed {
		s.gone[name] = now
	}
	s.capacity.Release()
	s.log.Info("runner removed", append([]any{"runner", name, "busy", r.busy, "exit", how, "retire_ms", now.Sub(begin).Milliseconds(),
		"runners", len(s.runners), "shared_used", s.capacity.Used()}, usage...)...)
}

// usageAttrs returns what the runner name has used, as attributes of its "runner removed" record, or none if it cannot be
// read: the runner may have exited already.
func (s *Scaler) usageAttrs(name string) []any {
	ctx, cancel := context.WithTimeout(s.drainCtx, s.usageTimeout)
	defer cancel()
	u, err := s.rt.Usage(ctx, name)
	if err != nil {
		s.log.Debug("cannot read what the runner used", "runner", name, "error", err)
		return nil
	}
	return []any{
		"mem_peak_mib", math.Round(float64(u.MemoryPeak)/(1<<20)*10) / 10,
		"cpu_s", math.Round(u.CPU.Seconds()*100) / 100,
	}
}

// waitExit waits up to exitTimeout for the runner name to exit, and tells how the wait ended: "exited", "forced" (it
// did not exit in time, or pumi could not tell) or "stopped" (pumi is stopping). A wait that fails is tried again until
// the time is up, so that a short failure of incus does not cut off the runner.
func (s *Scaler) waitExit(name string) string {
	deadline := time.Now().Add(s.exitTimeout)
	var lastErr error
	for {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		wctx, cancel := context.WithTimeout(s.drainCtx, left+waitSlack)
		exited, err := s.rt.Wait(wctx, name, left)
		cancel()
		switch {
		case s.drainCtx.Err() != nil:
			return "stopped"
		case err == nil && exited:
			return "exited"
		case err == nil:
			s.log.Warn("runner did not exit in time; removing it by force", "runner", name, "exit_timeout_s", int(s.exitTimeout/time.Second))
			return "forced"
		default:
			lastErr = err
			s.log.Debug("wait for the runner to exit; trying again", "runner", name, "error", err)
		}
		if left = min(s.waitRetry, time.Until(deadline)); left <= 0 {
			break
		}
		t := time.NewTimer(left)
		select {
		case <-s.drainCtx.Done():
			t.Stop()
			return "stopped"
		case <-t.C:
		}
	}
	s.log.Warn("cannot wait for the runner to exit; removing it by force", "runner", name, "error", lastErr)
	return "forced"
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
	} else {
		s.gone[name] = s.now()
	}
	if !removeReg || s.removeRegistration(ctx, name, r.id) {
		if err := s.store.Delete(name); err != nil {
			s.log.Warn("delete runner record", "runner", name, "error", err)
		}
	}
	s.log.Info("runner removed", "runner", name, "busy", r.busy, "runners", len(s.runners), "shared_used", s.capacity.Used())
}

func (s *Scaler) Reconcile(ctx context.Context) {
	// The list is judged by when it was taken, not by when it is read below: the lock is held while runners start, which
	// can take longer than vanishGrace, and a runner started meanwhile is not in a list taken before.
	listed := s.now()
	names, err := s.rt.List(ctx, s.target.ID())
	if err != nil {
		s.log.Warn("list containers", "error", err)
	} else {
		present := make(map[string]bool, len(names))
		for _, n := range names {
			present[n] = true
		}
		s.mu.Lock()
		// Made once the lock is held, so that the wait for it takes nothing from the time of the removals.
		cctx, cancel := cleanupContext(ctx)
		for name, r := range s.runners {
			if !present[name] && listed.Sub(r.started) > vanishGrace {
				s.log.Info("runner container is gone", "runner", name, "busy", r.busy)
				s.retireLocked(cctx, name, true)
			}
		}
		for name, at := range s.gone {
			if listed.Sub(at) > goneMemory {
				delete(s.gone, name)
			}
		}
		var stray []string
		for _, n := range names {
			if !s.knowsLocked(n) {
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

// knowsLocked reports whether name is a runner of the scaler, one that is exiting, or one removed lately.
func (s *Scaler) knowsLocked(name string) bool {
	if _, ok := s.runners[name]; ok {
		return true
	}
	if _, ok := s.exiting[name]; ok {
		return true
	}
	_, ok := s.gone[name]
	return ok
}

// Shutdown removes the runners at once: it stops waiting for the exiting ones, and does not wait for the others.
func (s *Scaler) Shutdown(ctx context.Context) {
	s.mu.Lock()
	s.stopping = true
	s.shutdownCtx = ctx
	s.mu.Unlock()
	// The exiting runners are removed beside the others.
	s.stopDrains()
	defer s.drains.Wait()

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

// tracks reports whether the scaler has the runner name. It does not wait for a scaler that is held up (it holds its lock
// while the Runner VM and GitHub answer, for minutes at worst), and then says yes: its records are looked at next time.
func (s *Scaler) tracks(name string) bool {
	if !s.mu.TryLock() {
		return true
	}
	defer s.mu.Unlock()
	if _, ok := s.runners[name]; ok {
		return true
	}
	_, ok := s.exiting[name]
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

// MarkBusy marks the runners among names as busy, as their job started messages do, which GitHub may send only when the
// job completes. Names of other runners are ignored.
func (s *Scaler) MarkBusy(names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range names {
		if r, ok := s.runners[n]; ok {
			r.busy = true
		}
	}
}

// Stats is what a target looked like when TakeStats was called, and what the
// shared cap did to it since the call before.
type Stats struct {
	Idle, Busy int
	// Exiting is the number of runners whose job completed and that pumi waits for to exit. They hold slots of the
	// shared cap.
	Exiting int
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
		Exiting:       len(s.exiting),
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
