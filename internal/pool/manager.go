package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/yagihash/pumi/internal/attest"
	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/github"
	"github.com/yagihash/pumi/internal/podman"
	"github.com/yagihash/pumi/internal/state"
)

const (
	defaultRunnerGroupID = 1

	reconcileInterval = 20 * time.Second
	statsInterval     = time.Minute
	shutdownTimeout   = 90 * time.Second
	// drainedStopTimeout bounds the removal of the runners after a drain: TimeoutStopSec of the unit holds the drain and
	// this.
	drainedStopTimeout = 45 * time.Second
	minBackoff         = 5 * time.Second
	maxBackoff         = 5 * time.Minute
	// sessionCloseTimeout bounds the deleting of a target's message session when its listener ends. pumi waits for it
	// when it stops, and the scaleset client tries a request again for many minutes.
	sessionCloseTimeout = 10 * time.Second
)

type managerRuntime interface {
	Runtime
	imageRuntime
	RemoveAll(ctx context.Context) ([]string, error)
	Ready(ctx context.Context) error
	busyLister
}

// busyLister tells which runners are running a job, by the names of their containers.
type busyLister interface {
	Busy(ctx context.Context) ([]string, error)
}

type managerStore interface {
	Store
	List() ([]state.Runner, error)
}

type Manager struct {
	cfg     *config.Config
	rt      managerRuntime
	store   managerStore
	cap     *Capacity
	log     *slog.Logger
	version string
	commit  string

	key     string
	targets *targetSet
	images  *runnerImage

	mu      sync.Mutex
	clients map[string]*scaleset.Client // by lower-case repository

	ready *readyWait // how to wait on start; nil is defaultReadyWait
}

func (m *Manager) readyWait() readyWait {
	if m.ready != nil {
		return *m.ready
	}
	return defaultReadyWait
}

func NewManager(cfg *config.Config, log *slog.Logger, version, commit string) (*Manager, error) {
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("open state dir: %w", err)
	}
	m := &Manager{
		cfg:     cfg,
		rt:      podman.New(cfg.Incus.Command, cfg.Incus.Instance),
		store:   store,
		cap:     NewCapacity(cfg.MaxRunners),
		log:     log,
		version: version,
		commit:  commit,
		clients: map[string]*scaleset.Client{},
	}
	m.targets = newTargetSet(m, log)
	return m, nil
}

// Run serves the targets until ctx is done or drain is closed. When ctx is done, pumi removes the runners at once. When
// drain is closed, pumi takes no new jobs and waits up to drain_timeout_seconds for the running ones to finish before it
// removes the runners; ctx being done during the wait cuts it short.
func (m *Manager) Run(ctx context.Context, drain <-chan struct{}) error {
	key, err := m.cfg.PrivateKey()
	if err != nil {
		return err
	}
	m.key = key

	// loopCtx ends when ctx does or pumi drains. It bounds the start and the loops; the targets keep listening and
	// reconciling on ctx while pumi drains, so that the runners of the jobs that finish are removed.
	loopCtx, stopLoops := context.WithCancel(ctx)
	defer stopLoops()
	go func() {
		select {
		case <-drain:
			stopLoops()
		case <-loopCtx.Done():
		}
	}()

	for _, t := range m.cfg.Targets {
		if _, err := m.client(t.Repository); err != nil {
			return fmt.Errorf("client for %s: %w", t.Repository, err)
		}
	}

	// The App is needed for the wait below whether or not auto_targets or runner.verify use it.
	app, err := github.NewApp(m.cfg.GitHubApp.ClientID, m.cfg.GitHubApp.InstallationID, key, "", "pumi/"+m.version)
	if err != nil {
		return err
	}
	// Right after the host starts, the Runner VM and the name lookups may not be ready yet: wait for them, so that pumi
	// does not exit and get restarted by systemd. Told to stop meanwhile, pumi has started nothing and stops.
	if err := waitReady(loopCtx, m.log.With("phase", "start"), m.readyWait(), []readyCheck{
		vmReadyCheck(m.cfg.Incus.Instance, m.rt.Ready),
		gitHubReadyCheck(app.Ready),
	}); err != nil {
		if loopCtx.Err() != nil {
			m.log.Info("stopped while waiting for the Runner VM and GitHub")
			return nil
		}
		return fmt.Errorf("wait for the start: %w", err)
	}

	var verifier Verifier
	if v := m.cfg.Runner.Verify; v != nil {
		verifier = &attest.GH{
			Command: v.Command,
			Dir:     filepath.Join(m.cfg.StateDir, "gh"),
			Policy:  attest.Policy{Repository: v.Repository, SignerWorkflow: v.SignerWorkflow, SourceRef: v.SourceRef},
			Token:   app.MetadataToken,
		}
	}
	m.images = newRunnerImage(m.cfg.Runner.Image, m.rt, verifier, m.log.With("phase", "image"))

	var inst Installation
	var auto []config.Target
	var approved *approvals
	if m.cfg.AutoTargets.Enabled {
		inst = app
		approved = newApprovals(time.Duration(m.cfg.AutoTargets.RefreshMinutes) * time.Minute)
		auto, err = autoTargets(loopCtx, m.cfg, inst, approved, m.log.With("phase", "auto_targets"))
		if err != nil && loopCtx.Err() == nil {
			m.log.Error("list the auto targets; serving the targets of the configuration only until the next refresh", "error", err)
		}
		for _, t := range auto {
			// Clients for the auto targets let the sweep remove the registrations an earlier run left in them.
			if _, err := m.client(t.Repository); err != nil {
				m.log.Error("client for an auto target", "repository", t.Repository, "error", err)
			}
		}
	}

	if err := m.pullImage(loopCtx); err != nil {
		if loopCtx.Err() != nil {
			m.log.Info("stopped while pulling the runner image")
			return nil
		}
		return err
	}

	if err := m.sweep(loopCtx, m.registrationClients()); err != nil {
		if loopCtx.Err() != nil {
			m.log.Info("stopped while removing what an earlier run left")
			return nil
		}
		return err
	}

	m.startTargets(ctx, loopCtx)
	if m.cfg.AutoTargets.Enabled {
		m.applyTargets(ctx, loopCtx, auto)
	}

	var wg sync.WaitGroup
	wg.Go(func() { m.keepTargets(ctx, loopCtx, minBackoff, maxBackoff) })
	if m.cfg.AutoTargets.Enabled {
		wg.Go(func() { m.removeExcluded(loopCtx) })
	}
	wg.Go(func() { m.refreshImage(loopCtx) })
	wg.Go(func() { m.statsLoop(loopCtx) })
	wg.Go(func() { m.retryLeftoversLoop(loopCtx) })
	wg.Go(func() { m.watchTargetPolicies(loopCtx, app) })
	if inst != nil {
		wg.Go(func() { m.refreshAutoTargets(ctx, loopCtx, inst, approved, auto) })
	}
	wg.Wait()

	timeout := shutdownTimeout
	if ctx.Err() == nil {
		drainAll(ctx, m.targets.scalers(), time.Duration(m.cfg.DrainTimeoutSeconds)*time.Second, drainPoll, m.log)
		timeout = drainedStopTimeout
	}
	m.stopTargetsWithin(ctx, timeout)
	return nil
}

// startTargets starts the targets of the configuration. One that cannot be started (its repository left the
// installation, GitHub refuses it for now) is logged and left to keepTargets: the others are served all the same.
// Told to stop while starting, pumi starts no more targets; it drains the ones started (they may have taken jobs).
func (m *Manager) startTargets(ctx, loopCtx context.Context) {
	for _, t := range m.cfg.Targets {
		if loopCtx.Err() != nil {
			return
		}
		if err := m.targets.add(ctx, loopCtx, t); err != nil && loopCtx.Err() == nil {
			m.log.Error("start target; trying again shortly", "repository", t.Repository, "scale_set", t.ScaleSet, "error", err)
		}
	}
}

// keepTargets keeps the targets served until loopCtx is done. It starts anew the ones that stopped being served by
// themselves (their scale set was gone on GitHub), and starts the ones of the configuration that are not served: they
// failed to start, on start or anew. The wait between the tries of those starts at first and doubles up to most, so that
// a target that cannot be served for long costs a few requests every few minutes. An auto target that is not served is
// left to the refresh of the auto targets.
func (m *Manager) keepTargets(ctx, loopCtx context.Context, first, most time.Duration) {
	backoff := first
	var next time.Time // when the targets left are tried; zero while none is left
	for {
		m.targets.restartEnded(ctx, loopCtx)
		var left []config.Target
		for _, t := range m.cfg.Targets {
			if !m.targets.has(targetKey(t)) {
				left = append(left, t)
			}
		}
		var retry <-chan time.Time
		switch {
		case len(left) == 0:
			backoff, next = first, time.Time{}
		case next.IsZero():
			next = time.Now().Add(backoff + rand.N(backoff/2+1))
			fallthrough
		default:
			retry = time.After(time.Until(next))
		}
		select {
		case <-loopCtx.Done():
			return
		case <-m.targets.ended:
			continue
		case <-retry:
		}
		next = time.Time{}
		backoff = min(backoff*2, most)
		for _, t := range left {
			if loopCtx.Err() != nil {
				return
			}
			if err := m.targets.add(ctx, loopCtx, t); err != nil && loopCtx.Err() == nil {
				m.log.Error("start target; trying again", "repository", t.Repository, "scale_set", t.ScaleSet, "error", err,
					"in", backoff.Round(time.Second))
			}
		}
	}
}

func (m *Manager) stopTargetsWithin(ctx context.Context, timeout time.Duration) {
	m.log.Info("shutting down: removing runners")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	m.targets.stopAll(sctx)
}

// client returns the scaleset client of repository, made once.
func (m *Manager) client(repository string) (*scaleset.Client, error) {
	repo := strings.ToLower(repository)
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[repo]; ok {
		return c, nil
	}
	c, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: config.Target{Repository: repository}.GitHubConfigURL(),
		GitHubAppAuth: scaleset.GitHubAppAuth{
			ClientID:       m.cfg.GitHubApp.ClientID,
			InstallationID: m.cfg.GitHubApp.InstallationID,
			PrivateKey:     m.key,
		},
		SystemInfo: m.systemInfo(0),
	})
	if err != nil {
		return nil, err
	}
	m.clients[repo] = c
	return c, nil
}

// dropClient forgets the client of repository once no target of it is served.
func (m *Manager) dropClient(repository string) {
	if m.targets.hasRepository(repository) {
		return
	}
	m.mu.Lock()
	delete(m.clients, strings.ToLower(repository))
	m.mu.Unlock()
}

func (m *Manager) registrationClients() map[string]RegistrationClient {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]RegistrationClient, len(m.clients))
	for k, c := range m.clients {
		out[k] = c
	}
	return out
}

// prepare implements targetHooks.
func (m *Manager) prepare(ctx context.Context, t config.Target) (*targetRun, error) {
	c, err := m.client(t.Repository)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	ss, err := ensureScaleSet(ctx, c, t)
	if err != nil {
		return nil, err
	}
	log := targetLogger(m.log, t, ss.ID)
	log.Info("scale set ready", "labels", labelNames(ss.Labels))
	sc := NewScaler(t, m.cfg.Runner, ss.ID, c, m.rt, m.store, m.cap, log)
	if m.images != nil {
		sc.images = m.images
	}
	return &targetRun{t: t, client: c, scaleSet: ss, log: log, scaler: sc}, nil
}

// serve implements targetHooks.
func (m *Manager) serve(ctx context.Context, r *targetRun, lost func()) {
	serveWith(ctx, lost,
		func(ctx context.Context) bool { return m.listen(ctx, r) },
		func(ctx context.Context) { m.reconcileLoop(ctx, r) })
}

// serveWith runs listen and reconcile until ctx is done, and calls lost when listen says that the scale set is gone.
func serveWith(ctx context.Context, lost func(), listen func(context.Context) bool, reconcile func(context.Context)) {
	var wg sync.WaitGroup
	wg.Go(func() {
		if listen(ctx) {
			lost()
		}
	})
	wg.Go(func() { reconcile(ctx) })
	wg.Wait()
}

// retire implements targetHooks: it deletes the scale set of an auto target that is no longer wanted, if the App can
// still reach the repository.
func (m *Manager) retire(ctx context.Context, r *targetRun) {
	defer m.dropClient(r.t.Repository)
	if err := r.client.DeleteRunnerScaleSet(ctx, r.scaleSet.ID); err != nil {
		r.log.Warn("cannot delete the scale set of a removed target; it is left on GitHub (pumi delete-scale-set deletes it)", "error", err)
		return
	}
	r.log.Info("scale set deleted")
}

// applyTargets serves the targets of the configuration and auto, until stop is done. The targets it starts are served
// until ctx is done.
func (m *Manager) applyTargets(ctx, stop context.Context, auto []config.Target) {
	want := append(append([]config.Target{}, m.cfg.Targets...), auto...)
	m.targets.applyUntil(ctx, stop, want)
	if n := m.targets.minIdle(); n > m.cfg.MaxRunners {
		m.log.Warn("the min_idle of the targets add up to more than max_runners; some targets get fewer idle runners", "min_idle", n, "max_runners", m.cfg.MaxRunners)
	}
}

// refreshAutoTargets refreshes the auto targets until loopCtx is done. The targets it starts are served until ctx is
// done. approved is the memory of the approval policies, and auto the auto targets, both of the listing on start.
func (m *Manager) refreshAutoTargets(ctx, loopCtx context.Context, inst Installation, approved *approvals, auto []config.Target) {
	t := time.NewTicker(time.Duration(m.cfg.AutoTargets.RefreshMinutes) * time.Minute)
	defer t.Stop()
	log := m.log.With("phase", "auto_targets")
	for {
		select {
		case <-loopCtx.Done():
			return
		case <-t.C:
		}
		auto = m.nextAutoTargets(loopCtx, inst, approved, auto, log)
		if loopCtx.Err() != nil {
			return
		}
		m.applyTargets(ctx, loopCtx, auto)
	}
}

// nextAutoTargets returns the auto targets of a refresh, given those of the refresh before.
func (m *Manager) nextAutoTargets(ctx context.Context, inst Installation, approved *approvals, before []config.Target, log *slog.Logger) []config.Target {
	auto, err := autoTargets(ctx, m.cfg, inst, approved, log)
	if err == nil || ctx.Err() != nil {
		return auto
	}
	log.Warn("list the auto targets; keeping the targets of the last refresh, but for public ones whose approval policy does not allow it", "error", err)
	return keepUnlisted(ctx, before, inst, approved, log)
}

// watchTargetPolicies warns, on start and every policyCheckInterval, about the targets of the configuration in public
// repositories that let workflows from pull requests of forks run without approval.
func (m *Manager) watchTargetPolicies(ctx context.Context, inst Installation) {
	if len(m.cfg.Targets) == 0 {
		return
	}
	log := m.log.With("phase", "targets")
	t := time.NewTicker(policyCheckInterval)
	defer t.Stop()
	for {
		warnLooseTargets(ctx, m.cfg, inst, log)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// removeExcluded deletes the auto scale sets that an earlier run may have left in the repositories of
// auto_targets.exclude. A repository the App cannot reach is skipped.
func (m *Manager) removeExcluded(ctx context.Context) {
	a := m.cfg.AutoTargets
	owner, err := os.Hostname()
	if err != nil || owner == "" {
		owner = "pumi"
	}
	for _, repo := range a.Exclude {
		if ctx.Err() != nil {
			return
		}
		if m.cfg.HasTarget(repo, a.ScaleSet) {
			continue
		}
		log := m.log.With("repository", repo, "scale_set", a.ScaleSet, "phase", "exclude")
		c, err := m.client(repo)
		if err != nil {
			log.Warn("client for an excluded repository", "error", err)
			continue
		}
		deleteExcluded(ctx, &clientDeleter{Client: c, owner: owner + "-exclude", log: log}, a.ScaleSet, log)
		m.dropClient(repo)
	}
}

// deleteExcluded deletes the scale set name of an excluded repository, if there is one and nothing listens on it. A
// scale set with a listener is not what an earlier run left behind: another process serves it, and it is left alone.
// Runners still registered to it do not keep it, as an earlier run that was killed leaves such registrations.
func deleteExcluded(ctx context.Context, d ScaleSetDeleter, name string, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	ss, err := d.GetRunnerScaleSet(ctx, defaultRunnerGroupID, name)
	if err != nil {
		log.Debug("cannot look for the scale set of an excluded repository", "error", err)
		return
	}
	if ss == nil {
		return
	}
	// Taking the message session of the scale set tells whether a listener holds it, and keeps listeners away until it
	// is deleted.
	_, _, release, err := d.RegisteredRunners(ctx, ss)
	if err != nil {
		log.Warn("cannot delete the scale set of an excluded repository", "scale_set_id", ss.ID, "error", err)
		return
	}
	defer release()
	if err := d.DeleteRunnerScaleSet(ctx, ss.ID); err != nil {
		log.Warn("cannot delete the scale set of an excluded repository", "scale_set_id", ss.ID, "error", err)
		return
	}
	log.Info("deleted the scale set of an excluded repository", "scale_set_id", ss.ID)
}

func (m *Manager) systemInfo(scaleSetID int) scaleset.SystemInfo {
	return scaleset.SystemInfo{System: "pumi", Version: m.version, CommitSHA: m.commit, ScaleSetID: scaleSetID, Subsystem: "controller"}
}

func labelNames(ls []scaleset.Label) []string {
	out := make([]string, 0, len(ls))
	for _, l := range ls {
		out = append(out, l.Name)
	}
	return out
}

func ensureScaleSet(ctx context.Context, c *scaleset.Client, t config.Target) (*scaleset.RunnerScaleSet, error) {
	labels := []scaleset.Label{{Name: t.ScaleSet}}
	for _, l := range t.Labels {
		if l != t.ScaleSet {
			labels = append(labels, scaleset.Label{Name: l})
		}
	}
	want := &scaleset.RunnerScaleSet{
		Name:          t.ScaleSet,
		RunnerGroupID: defaultRunnerGroupID,
		Labels:        labels,
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
	ss, err := c.GetRunnerScaleSet(ctx, defaultRunnerGroupID, t.ScaleSet)
	if err != nil {
		return nil, fmt.Errorf("get: %w", err)
	}
	if ss == nil {
		ss, err = c.CreateRunnerScaleSet(ctx, want)
		if err != nil {
			return nil, fmt.Errorf("create: %w", err)
		}
		return ss, nil
	}
	ss, err = c.UpdateRunnerScaleSet(ctx, ss.ID, want)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	return ss, nil
}

func (m *Manager) sweep(ctx context.Context, clients map[string]RegistrationClient) error {
	names, err := m.rt.RemoveAll(ctx)
	if err != nil {
		return fmt.Errorf("sweep: remove containers left behind: %w", err)
	}
	if len(names) > 0 {
		m.log.Info("sweep: removed containers", "names", names)
	}
	retryLeftovers(ctx, m.store, nil, clients, time.Now(), 0, m.log.With("phase", "sweep"))
	return nil
}

func (m *Manager) retryLeftoversLoop(ctx context.Context) {
	t := time.NewTicker(leftoverInterval)
	defer t.Stop()
	log := m.log.With("phase", "retry")
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		retryLeftovers(ctx, m.store, m.targets.scalers(), m.registrationClients(), time.Now(), leftoverMinAge, log)
	}
}

// goneAfterFailures is how many times in a row the listener of a target fails before pumi looks whether its scale set
// is still on GitHub.
const goneAfterFailures = 3

// listen runs the listener of r until ctx is done, and starts it again when it fails. It returns before that, and
// true, when the scale set of r is gone on GitHub: no listener can be started for it then, and the target is started
// anew, which makes the scale set again.
func (m *Manager) listen(ctx context.Context, r *targetRun) bool {
	owner, err := os.Hostname()
	if err != nil || owner == "" {
		owner = "pumi"
	}
	return listenUntilGone(ctx, r.log, minBackoff, maxBackoff,
		func(ctx context.Context) error { return m.listenOnce(ctx, r, owner) },
		func(ctx context.Context) bool { return scaleSetGone(ctx, r.client, r.t.ScaleSet, r.scaleSet.ID) })
}

// listenUntilGone calls once (a listener, which returns when it fails) again and again until ctx is done, with a wait
// between the calls that starts at first and doubles up to most. After goneAfterFailures failures in a row it asks gone
// after each wait, and returns true when gone does.
func listenUntilGone(ctx context.Context, log *slog.Logger, first, most time.Duration, once func(context.Context) error, gone func(context.Context) bool) bool {
	backoff := first
	failures := 0
	for ctx.Err() == nil {
		started := time.Now()
		err := once(ctx)
		if ctx.Err() != nil {
			return false
		}
		if time.Since(started) > 10*time.Minute {
			backoff, failures = first, 0
		}
		failures++
		wait := backoff + rand.N(backoff/2+1)
		log.Error("listener stopped; restarting", "error", err, "in", wait.Round(time.Second))
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		backoff = min(backoff*2, most)
		if failures >= goneAfterFailures && gone(ctx) {
			log.Error("the scale set is gone on GitHub (it was deleted there); starting the target anew, which makes it again", "error", err)
			return true
		}
	}
	return false
}

type scaleSetGetter interface {
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
}

// scaleSetGone reports whether GitHub no longer has the scale set id under name: it was deleted there, or deleted and
// made again. A lookup that fails tells nothing, and the scale set is taken to be there.
func scaleSetGone(ctx context.Context, c scaleSetGetter, name string, id int) bool {
	gctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ss, err := c.GetRunnerScaleSet(gctx, defaultRunnerGroupID, name)
	return err == nil && (ss == nil || ss.ID != id)
}

func (m *Manager) listenOnce(ctx context.Context, r *targetRun, owner string) error {
	session, err := r.client.MessageSessionClient(ctx, r.scaleSet.ID, owner)
	if err != nil {
		return fmt.Errorf("message session: %w", err)
	}
	defer closeSession(ctx, session, r.log)
	r.scaler.SetAcquirer(session)
	l, err := listener.New(session, listener.Config{
		ScaleSetID: r.scaleSet.ID,
		MaxRunners: r.t.MaxRunners,
		Logger:     r.log.WithGroup("listener"),
	})
	if err != nil {
		return fmt.Errorf("listener: %w", err)
	}
	// While pumi drains, the listener tells GitHub that the scale set takes no jobs.
	r.scaler.SetListener(l)
	r.log.Info("listening for jobs")
	err = l.Run(ctx, r.scaler)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

type sessionCloser interface {
	Close(ctx context.Context) error
}

// closeSession deletes the message session of a listener that ended. The listener ends when its context is done (the
// target is removed, pumi stops), so the request gets a context of its own; a session GitHub does not delete in time is
// left to expire.
func closeSession(ctx context.Context, session sessionCloser, log *slog.Logger) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCloseTimeout)
	defer cancel()
	if err := session.Close(cctx); err != nil {
		log.Warn("close message session", "error", err)
	}
}

// reconcileLoop reconciles the target every reconcileInterval, and lets it take a slot of the shared cap when one comes
// free.
func (m *Manager) reconcileLoop(ctx context.Context, r *targetRun) {
	t := time.NewTicker(reconcileInterval)
	defer t.Stop()
	for {
		changed := m.cap.Changed()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.scaler.Reconcile(ctx)
		case <-changed:
			// Every target is woken by every slot that comes free, that is, by every job that ends: here it only starts
			// the runner it may be waiting for. Listing its containers too would run a command in the Runner VM for
			// each target each time; the ticks do that.
			r.scaler.Fill(ctx)
		}
	}
}

// pullImage pulls the runner image at the start. Without runner.verify, pumi cannot start runners when the pull fails,
// and stops. With it, pumi serves the targets without runners until refreshImage verifies an image.
func (m *Manager) pullImage(ctx context.Context) error {
	m.log.Info("pulling runner image", "image", m.cfg.Runner.Image, "verify", m.cfg.Runner.Verify != nil)
	// incus exec may reach the VM before the network inside it works: try the pull again until it works, then refresh
	// (pull again, which only checks the registry, and verify).
	err := waitReady(ctx, m.log.With("phase", "start"), m.readyWait(), []readyCheck{pullCheck(m.cfg.Runner.Image, m.rt.Pull)})
	if err == nil {
		err = m.images.refresh(ctx)
	}
	if err == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	if m.images.verifier == nil {
		return fmt.Errorf("pull runner image: %w", err)
	}
	m.images.logFailure(err)
	return nil
}

func (m *Manager) refreshImage(ctx context.Context) {
	// A configuration that was loaded has at least 1 hour here. The floor is for one made in code without it, which
	// would otherwise pull without a pause.
	every := max(time.Duration(m.cfg.Runner.ImageRefreshHours)*time.Hour, time.Hour)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.images.next(every)):
		}
		if err := m.images.refresh(ctx); err != nil && ctx.Err() == nil {
			m.images.logFailure(err)
		}
	}
}

func (m *Manager) statsLoop(ctx context.Context) {
	t := time.NewTicker(statsInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		logStats(ctx, m.log, m.cap, m.rt, m.targets.list())
	}
}

// logStats writes a "stats" record for each target and a "stats total" record
// for all of them. The counts of the shared cap cover the time since the
// records before. When ctx is done before every target gave its stats, it
// writes nothing.
//
// Before, it asks the Runner VM once, for all targets, which runners are
// running a job. When that fails, the runners count as busy from their job
// started messages only.
func logStats(ctx context.Context, log *slog.Logger, capacity *Capacity, rt busyLister, runs []*targetRun) {
	all := make([]Stats, len(runs))
	taken := make(chan struct{})
	go func() {
		defer close(taken)
		var working []string
		if capacity.Used() > 0 {
			var err error
			if working, err = rt.Busy(ctx); err != nil && ctx.Err() == nil {
				log.Warn("look for the runners that are running a job; those without a job started message count as idle", "error", err)
			}
		}
		// A scaler holds its lock while it starts a runner; take the stats of all
		// targets at once so that a slow start delays only its own target.
		var wg sync.WaitGroup
		for i, r := range runs {
			wg.Go(func() {
				r.scaler.MarkBusy(working)
				all[i] = r.scaler.TakeStats()
			})
		}
		wg.Wait()
	}()
	select {
	case <-taken:
	case <-ctx.Done():
		// pumi is stopping: the drain does not wait for a target that is held up.
		return
	}
	var idle, busy, exiting, assigned, denied int
	for i, r := range runs {
		st := all[i]
		idle += st.Idle
		busy += st.Busy
		exiting += st.Exiting
		assigned += st.Assigned
		denied += st.CapDenied
		r.log.Info("stats", "idle", st.Idle, "busy", st.Busy, "exiting", st.Exiting, "assigned", st.Assigned, "want", st.Want,
			"max_runners", r.t.MaxRunners, "over_target_max", st.OverTargetMax,
			"cap_denied", st.CapDenied, "cap_wait_ms", st.CapWait.Milliseconds())
	}
	log.Info("stats total", "idle", idle, "busy", busy, "exiting", exiting, "assigned", assigned,
		"shared_used", capacity.Used(), "shared_max", capacity.Max(), "cap_denied", denied)
}

// targetLogger adds the attributes that identify a target to every record.
// Records written with the returned logger must not repeat these keys:
// slog does not merge them, so a JSON line would hold the same key twice.
func targetLogger(base *slog.Logger, t config.Target, scaleSetID int) *slog.Logger {
	return base.With("repository", t.Repository, "scale_set", t.ScaleSet, "scale_set_id", scaleSetID)
}
