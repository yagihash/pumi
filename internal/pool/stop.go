package pool

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// drainPoll is how often drainAll looks at how many runners are left.
const drainPoll = time.Second

// drainAll makes every scaler stop taking jobs and retire its idle runners, and waits up to timeout for the runners left
// (busy ones, and ones that exit after their job) to be gone. It returns early when ctx is done (pumi is told to stop
// at once), and reports whether every runner was gone.
func drainAll(ctx context.Context, scalers []*Scaler, timeout, poll time.Duration, log *slog.Logger) bool {
	begin := time.Now()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	var wg sync.WaitGroup
	for _, s := range scalers {
		wg.Go(func() { s.Drain(ctx) })
	}
	wg.Wait()

	left := pending(scalers)
	log.Info("draining: taking no new jobs and waiting for the running ones to finish",
		"waiting_runners", left, "drain_timeout_s", int(timeout/time.Second))
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for left > 0 {
		select {
		case <-ctx.Done():
			log.Warn("drain interrupted; stopping the runners left now",
				"waiting_runners", left, "waited_ms", time.Since(begin).Milliseconds())
			return false
		case <-deadline.C:
			log.Warn("drain timed out; stopping the runners left",
				"waiting_runners", left, "waited_ms", time.Since(begin).Milliseconds(), "drain_timeout_s", int(timeout/time.Second))
			return false
		case <-tick.C:
		}
		if n := pending(scalers); n != left {
			left = n
			if left > 0 {
				log.Info("draining", "waiting_runners", left, "waited_ms", time.Since(begin).Milliseconds())
			}
		}
	}
	log.Info("drain finished", "waited_ms", time.Since(begin).Milliseconds())
	return true
}

func pending(scalers []*Scaler) int {
	n := 0
	for _, s := range scalers {
		n += s.Pending()
	}
	return n
}
