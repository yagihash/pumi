package pool

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/yagihash/pumi/internal/state"
)

const (
	leftoverInterval = 10 * time.Minute
	leftoverMinAge   = 5 * time.Minute
)

type RecordStore interface {
	Store
	List() ([]state.Runner, error)
}

func removeLeftover(ctx context.Context, c RegistrationClient, store Store, log *slog.Logger, r state.Runner) {
	if c == nil {
		log.Warn("no target for the repository of a recorded runner; its registration is left (GitHub removes offline runners later)", "runner", r.Name, "repository", r.Repository)
	} else if r.RunnerID != 0 {
		// One registration that GitHub does not answer for must not hold up the others, nor the start of pumi.
		rctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		err := c.RemoveRunner(rctx, int64(r.RunnerID))
		cancel()
		if err != nil && !registrationGone(err) {
			log.Warn("remove registration of a runner left behind", "runner", r.Name, "runner_id", r.RunnerID, "error", err)
			return
		}
	}
	if err := store.Delete(r.Name); err != nil {
		log.Warn("delete record of a runner left behind", "runner", r.Name, "error", err)
		return
	}
	log.Info("removed runner left behind", "runner", r.Name, "runner_id", r.RunnerID)
}

func retryLeftovers(ctx context.Context, store RecordStore, scalers []*Scaler, clients map[string]RegistrationClient, now time.Time, minAge time.Duration, log *slog.Logger) {
	recs, err := store.List()
	if err != nil {
		log.Warn("read runner records", "error", err)
	}
	for _, r := range recs {
		if ctx.Err() != nil {
			return
		}
		if minAge > 0 && !r.CreatedAt.IsZero() {
			if age := now.Sub(r.CreatedAt); age >= 0 && age < minAge {
				continue
			}
		}
		tracked := false
		for _, s := range scalers {
			if s.owns(r) {
				tracked = s.tracks(r.Name)
				break
			}
		}
		if tracked {
			continue
		}
		removeLeftover(ctx, clients[strings.ToLower(r.Repository)], store, log, r)
	}
}
