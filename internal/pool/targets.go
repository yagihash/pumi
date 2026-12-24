package pool

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

// prepareTimeout bounds the making of a target's scale set. The scaleset client tries a request again for much longer;
// a target that is not ready by then is left for the next try, and the other targets do not wait for it.
const prepareTimeout = 2 * time.Minute

// targetRun is a target being served: its scale set, its scaler, and the goroutines that listen and reconcile.
type targetRun struct {
	t        config.Target
	client   *scaleset.Client
	scaleSet *scaleset.RunnerScaleSet
	scaler   *Scaler
	log      *slog.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup
	// ended is set when the target stopped being served by itself (its scale set is gone on GitHub). restartEnded then
	// stops it and starts the target anew.
	ended atomic.Bool
}

// targetHooks does the work of a targetSet that talks to GitHub and podman.
type targetHooks interface {
	// prepare makes the scale set of t and a scaler for it, and does not start anything.
	prepare(ctx context.Context, t config.Target) (*targetRun, error)
	// serve listens and reconciles for r until ctx is done. It calls lost when the target cannot be listened for any more
	// and has to be started anew: its scale set is gone on GitHub. It goes on reconciling then, so that a runner that ends
	// meanwhile is noticed: a drain waits for the runners, and starts nothing anew.
	serve(ctx context.Context, r *targetRun, lost func())
	// retire is called after a target that is no longer wanted has stopped and its runners are removed.
	retire(ctx context.Context, r *targetRun)
}

// targetSet holds the targets being served, and starts and stops them while pumi runs.
type targetSet struct {
	hooks targetHooks
	log   *slog.Logger

	// changing is held while a target is started or removed. Two loops start targets (the refresh of the auto targets,
	// and the tries of those of the configuration that failed): one at a time, so that none is started twice.
	changing sync.Mutex

	mu   sync.Mutex
	runs map[string]*targetRun // by targetKey

	// ended gets a value when a target stopped being served by itself, for the loop that calls restartEnded.
	ended chan struct{}
}

func newTargetSet(h targetHooks, log *slog.Logger) *targetSet {
	return &targetSet{hooks: h, log: log, runs: map[string]*targetRun{}, ended: make(chan struct{}, 1)}
}

// add starts serving t, unless it is served already. The target is made ready until stop is done (pumi drains) or
// prepareTimeout passed; once started, it is served until ctx is done.
func (s *targetSet) add(ctx, stop context.Context, t config.Target) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	return s.start(ctx, stop, t)
}

// start is add for a caller that holds changing.
func (s *targetSet) start(ctx, stop context.Context, t config.Target) error {
	key := targetKey(t)
	if s.has(key) {
		return nil
	}
	pctx, cancel := context.WithTimeout(stop, prepareTimeout)
	r, err := s.hooks.prepare(pctx, t)
	cancel()
	if err != nil {
		return err
	}
	rctx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.wg.Go(func() {
		s.hooks.serve(rctx, r, func() {
			r.ended.Store(true)
			select {
			case s.ended <- struct{}{}:
			default:
			}
		})
	})
	s.mu.Lock()
	s.runs[key] = r
	s.mu.Unlock()
	return nil
}

// restartEnded stops the targets that stopped being served by themselves, removes their runners, and starts them anew,
// until stop is done. One that cannot be started is no longer served: whoever keeps the targets served starts it later.
func (s *targetSet) restartEnded(ctx, stop context.Context) {
	s.changing.Lock()
	defer s.changing.Unlock()
	for _, r := range s.list() {
		if stop.Err() != nil {
			return
		}
		if !r.ended.Load() {
			continue
		}
		s.mu.Lock()
		delete(s.runs, targetKey(r.t))
		s.mu.Unlock()
		r.log.Info("stopping the target and removing its runners, to start it anew")
		sctx, cancel := removalContext(ctx, stop)
		stopRun(sctx, r)
		cancel()
		if err := s.start(ctx, stop, r.t); err != nil && stop.Err() == nil {
			s.log.Error("start target anew; trying again later", "repository", r.t.Repository, "scale_set", r.t.ScaleSet, "error", err)
		}
	}
}

// stopGrace is how long the removal of a single target's runners goes on once pumi drains or stops. The drain of the
// other targets waits for it, out of the time systemd gives pumi to stop. What is left is removed at the next start.
const stopGrace = 15 * time.Second

// removalContext returns the context for the removal of a target's runners while pumi runs: it lasts shutdownTimeout,
// and no longer than stopGrace after stop is done.
func removalContext(ctx, stop context.Context) (context.Context, context.CancelFunc) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	unhook := context.AfterFunc(stop, func() {
		select {
		case <-time.After(stopGrace):
			cancel()
		case <-rctx.Done():
		}
	})
	return rctx, func() {
		unhook()
		cancel()
	}
}

// stopRun stops serving r and removes its runners.
func stopRun(ctx context.Context, r *targetRun) {
	r.cancel()
	r.wg.Wait()
	r.scaler.Shutdown(ctx)
}

// remove stops serving the target key, removes its runners, and retires it. The caller holds changing.
func (s *targetSet) remove(ctx context.Context, key string) {
	s.mu.Lock()
	r, ok := s.runs[key]
	delete(s.runs, key)
	s.mu.Unlock()
	if !ok {
		return
	}
	r.log.Info("target removed; stopping its listener and removing its runners")
	stopRun(ctx, r)
	s.hooks.retire(ctx, r)
}

// apply makes the targets served those of want: it starts the ones not served, and stops and retires the served ones
// not in want. A target that fails to start is logged and left for the next apply.
func (s *targetSet) apply(ctx context.Context, want []config.Target) {
	s.applyUntil(ctx, ctx, want)
}

// applyUntil is apply that stops between targets once stop is done (pumi drains). The targets it starts are served until
// ctx is done.
func (s *targetSet) applyUntil(ctx, stop context.Context, want []config.Target) {
	s.changing.Lock()
	defer s.changing.Unlock()
	keep := make(map[string]bool, len(want))
	for _, t := range want {
		keep[targetKey(t)] = true
	}
	for _, key := range s.keys() {
		if stop.Err() != nil {
			return
		}
		if !keep[key] {
			rctx, cancel := removalContext(ctx, stop)
			s.remove(rctx, key)
			cancel()
		}
	}
	for _, t := range want {
		if stop.Err() != nil {
			return
		}
		if s.has(targetKey(t)) {
			continue
		}
		if err := s.start(ctx, stop, t); err != nil && stop.Err() == nil {
			s.log.Error("start target; trying again at the next refresh", "repository", t.Repository, "scale_set", t.ScaleSet, "error", err)
		}
	}
}

// stopAll stops every target and removes its runners, without retiring them (pumi is stopping).
func (s *targetSet) stopAll(ctx context.Context) {
	s.mu.Lock()
	runs := make([]*targetRun, 0, len(s.runs))
	for k, r := range s.runs {
		runs = append(runs, r)
		delete(s.runs, k)
	}
	s.mu.Unlock()
	for _, r := range runs {
		r.cancel()
	}
	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Go(func() { stopRun(ctx, r) })
	}
	wg.Wait()
}

func (s *targetSet) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.runs[key]
	return ok
}

// hasRepository reports whether a target of repository is served.
func (s *targetSet) hasRepository(repository string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if strings.EqualFold(r.t.Repository, repository) {
			return true
		}
	}
	return false
}

func (s *targetSet) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.runs))
	for k := range s.runs {
		out = append(out, k)
	}
	return out
}

func (s *targetSet) scalers() []*Scaler {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Scaler, 0, len(s.runs))
	for _, r := range s.runs {
		out = append(out, r.scaler)
	}
	return out
}

// list returns the targets served, ordered by their keys.
func (s *targetSet) list() []*targetRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.runs))
	for k := range s.runs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]*targetRun, 0, len(keys))
	for _, k := range keys {
		out = append(out, s.runs[k])
	}
	return out
}

// minIdle returns the min_idle of the targets served, added up.
func (s *targetSet) minIdle() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.runs {
		n += r.t.MinIdle
	}
	return n
}
