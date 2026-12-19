package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/podman"
	"github.com/yagihash/pumi/internal/state"
)

const (
	// The runner group of a repository-level scale set: repositories have only the default group, whose ID is 1.
	defaultRunnerGroupID = 1

	reconcileInterval = 20 * time.Second
	shutdownTimeout   = 90 * time.Second
	minBackoff        = 5 * time.Second
	maxBackoff        = 5 * time.Minute
)

// Manager runs every target of the configuration.
type Manager struct {
	cfg     *config.Config
	rt      *podman.Runtime
	store   *state.Store
	cap     *Capacity
	log     *slog.Logger
	version string
	commit  string
}

// NewManager returns a Manager for cfg.
func NewManager(cfg *config.Config, log *slog.Logger, version, commit string) (*Manager, error) {
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("open state dir: %w", err)
	}
	return &Manager{
		cfg:     cfg,
		rt:      podman.New(cfg.Incus.Command, cfg.Incus.Instance),
		store:   store,
		cap:     NewCapacity(cfg.MaxRunners),
		log:     log,
		version: version,
		commit:  commit,
	}, nil
}

type targetRun struct {
	t        config.Target
	client   *scaleset.Client
	scaleSet *scaleset.RunnerScaleSet
	scaler   *Scaler
	log      *slog.Logger
}

// Run starts every target and blocks until ctx is cancelled; then it removes every runner it started.
func (m *Manager) Run(ctx context.Context) error {
	key, err := m.cfg.PrivateKey()
	if err != nil {
		return err
	}

	clients := map[string]*scaleset.Client{}
	for _, t := range m.cfg.Targets {
		repo := strings.ToLower(t.Repository)
		if _, ok := clients[repo]; ok {
			continue
		}
		c, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: t.GitHubConfigURL(),
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID:       m.cfg.GitHubApp.ClientID,
				InstallationID: m.cfg.GitHubApp.InstallationID,
				PrivateKey:     key,
			},
			SystemInfo: m.systemInfo(0),
		})
		if err != nil {
			return fmt.Errorf("client for %s: %w", t.Repository, err)
		}
		clients[repo] = c
	}

	m.log.Info("pulling runner image", "image", m.cfg.Runner.Image)
	if err := m.rt.Pull(ctx, m.cfg.Runner.Image); err != nil {
		return fmt.Errorf("pull runner image: %w", err)
	}

	m.sweep(ctx, clients)

	runs := make([]*targetRun, 0, len(m.cfg.Targets))
	for _, t := range m.cfg.Targets {
		c := clients[strings.ToLower(t.Repository)]
		ss, err := ensureScaleSet(ctx, c, t)
		if err != nil {
			return fmt.Errorf("scale set %s of %s: %w", t.ScaleSet, t.Repository, err)
		}
		log := m.log.With("repository", t.Repository, "scale_set", t.ScaleSet, "scale_set_id", ss.ID)
		log.Info("scale set ready", "labels", labelNames(ss.Labels))
		runs = append(runs, &targetRun{
			t: t, client: c, scaleSet: ss, log: log,
			scaler: NewScaler(t, m.cfg.Runner, ss.ID, c, m.rt, m.store, m.cap, log),
		})
	}

	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Go(func() { m.listen(ctx, r) })
		wg.Go(func() { m.reconcileLoop(ctx, r) })
	}
	wg.Go(func() { m.refreshImage(ctx) })
	wg.Wait()

	m.log.Info("shutting down: removing runners")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	var swg sync.WaitGroup
	for _, r := range runs {
		swg.Go(func() { r.scaler.Shutdown(sctx) })
	}
	swg.Wait()
	return nil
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

// ensureScaleSet finds the scale set of t by name, creating it if there is none, and brings its labels and settings to
// what the configuration says. It is not deleted when pumi stops: jobs queued while pumi restarts keep waiting for it.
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
		// The image decides the runner's version (it is pulled again every image_refresh_hours).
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

// sweep removes what an earlier run left behind: every container that pumi started (after a crash, or a restart of pumi
// while the VM kept running) and the registrations of the runners it recorded. A job that such a runner was running is cut
// off; it fails on GitHub and can be run again.
func (m *Manager) sweep(ctx context.Context, clients map[string]*scaleset.Client) {
	names, err := m.rt.RemoveAll(ctx)
	if err != nil {
		m.log.Warn("sweep: remove containers", "error", err)
	} else if len(names) > 0 {
		m.log.Info("sweep: removed containers", "names", names)
	}
	recs, err := m.store.List()
	if err != nil {
		m.log.Warn("sweep: read records", "error", err)
	}
	for _, r := range recs {
		c := clients[strings.ToLower(r.Repository)]
		if c != nil && r.RunnerID != 0 {
			err := c.RemoveRunner(ctx, int64(r.RunnerID))
			if err != nil && !errors.Is(err, scaleset.NotFoundError) && !errors.Is(err, scaleset.RunnerNotFoundError) {
				// Keep the record: the next start tries again.
				m.log.Warn("sweep: remove registration", "runner", r.Name, "runner_id", r.RunnerID, "error", err)
				continue
			}
		} else if c == nil {
			m.log.Warn("sweep: no target for the repository of a recorded runner; its registration is left (GitHub removes offline runners later)", "runner", r.Name, "repository", r.Repository)
		}
		if err := m.store.Delete(r.Name); err != nil {
			m.log.Warn("sweep: delete record", "runner", r.Name, "error", err)
		}
		m.log.Info("sweep: removed runner left behind", "runner", r.Name, "runner_id", r.RunnerID)
	}
}

// listen runs the listener of one target, and starts it again (with a new message session) when it fails.
func (m *Manager) listen(ctx context.Context, r *targetRun) {
	owner, err := os.Hostname()
	if err != nil || owner == "" {
		owner = "pumi"
	}
	backoff := minBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err := m.listenOnce(ctx, r, owner)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Minute {
			backoff = minBackoff
		}
		wait := backoff + rand.N(backoff/2)
		r.log.Error("listener stopped; restarting", "error", err, "in", wait.Round(time.Second))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (m *Manager) listenOnce(ctx context.Context, r *targetRun, owner string) error {
	session, err := r.client.MessageSessionClient(ctx, r.scaleSet.ID, owner)
	if err != nil {
		return fmt.Errorf("message session: %w", err)
	}
	defer func() {
		if err := session.Close(context.WithoutCancel(ctx)); err != nil {
			r.log.Warn("close message session", "error", err)
		}
	}()
	r.scaler.SetAcquirer(session)
	l, err := listener.New(session, listener.Config{
		ScaleSetID: r.scaleSet.ID,
		MaxRunners: r.t.MaxRunners,
		Logger:     r.log.WithGroup("listener"),
	})
	if err != nil {
		return fmt.Errorf("listener: %w", err)
	}
	r.log.Info("listening for jobs")
	err = l.Run(ctx, r.scaler)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

// reconcileLoop runs Reconcile every reconcileInterval, and as soon as another target frees a slot of the shared cap.
func (m *Manager) reconcileLoop(ctx context.Context, r *targetRun) {
	t := time.NewTicker(reconcileInterval)
	defer t.Stop()
	for {
		changed := m.cap.Changed()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-changed:
		}
		r.scaler.Reconcile(ctx)
	}
}

// refreshImage pulls the runner image again every image_refresh_hours. Runners started after that use the new image.
func (m *Manager) refreshImage(ctx context.Context) {
	if m.cfg.Runner.ImageRefreshHours == 0 {
		return
	}
	t := time.NewTicker(time.Duration(m.cfg.Runner.ImageRefreshHours) * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := m.rt.Pull(ctx, m.cfg.Runner.Image); err != nil {
			m.log.Warn("refresh runner image", "error", err)
			continue
		}
		m.log.Info("runner image refreshed", "image", m.cfg.Runner.Image)
	}
}
