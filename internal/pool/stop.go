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

	// The scalers are told, and their runners counted, beside the wait below. A scaler holds its lock while it starts or
	// removes a runner, for as long as the Runner VM and GitHub take to answer: one that is held up must not keep the
	// drain past its time.
	stop := make(chan struct{})
	defer close(stop)
	counts := make(chan int)
	go func() {
		var wg sync.WaitGroup
		for _, s := range scalers {
			wg.Go(func() { s.Drain(ctx) })
		}
		wg.Wait()
		for {
			select {
			case counts <- pending(scalers):
			case <-stop:
				return
			}
			select {
			case <-time.After(poll):
			case <-stop:
				return
			}
		}
	}()

	// left is not known until every scaler has retired its idle runners.
	left, known := 0, false
	waited := func() []any {
		attrs := []any{"waited_ms", time.Since(begin).Milliseconds()}
		if known {
			return append([]any{"waiting_runners", left}, attrs...)
		}
		return append(attrs, "held_up", "a target is still starting or removing a runner")
	}
	for {
		select {
		case <-ctx.Done():
			log.Warn("drain interrupted; stopping the runners left now", waited()...)
			return false
		case <-deadline.C:
			log.Warn("drain timed out; stopping the runners left", append(waited(), "drain_timeout_s", int(timeout/time.Second))...)
			return false
		case n := <-counts:
			switch {
			case !known:
				log.Info("draining: taking no new jobs and waiting for the running ones to finish",
					"waiting_runners", n, "drain_timeout_s", int(timeout/time.Second))
			case n != left && n > 0:
				log.Info("draining", "waiting_runners", n, "waited_ms", time.Since(begin).Milliseconds())
			}
			left, known = n, true
			if left == 0 {
				log.Info("drain finished", "waited_ms", time.Since(begin).Milliseconds())
				return true
			}
		}
	}
}

func pending(scalers []*Scaler) int {
	n := 0
	for _, s := range scalers {
		n += s.Pending()
	}
	return n
}
