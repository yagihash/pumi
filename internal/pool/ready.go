package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"time"

	"github.com/yagihash/pumi/internal/github"
)

const (
	// readyTimeout bounds the wait on start for the Runner VM and GitHub: past it pumi exits with an error, and systemd
	// starts it again.
	readyTimeout = 5 * time.Minute
	// readyAttemptTimeout bounds one try, so that a try that hangs does not use up the wait.
	readyAttemptTimeout = 30 * time.Second
	readyMinInterval    = time.Second
	readyMaxInterval    = 10 * time.Second
)

// readyCheck is something pumi waits for on start. check fails until it is ready; an error that permanentError wraps
// ends the wait at once.
type readyCheck struct {
	name  string
	check func(ctx context.Context) error
	// unbounded leaves a try without readyWait.attemptTimeout and the deadline, for a try that may take long when it
	// works, such as pulling an image. A failed try past the deadline still ends the wait.
	unbounded bool
}

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func permanent(err error) error { return &permanentError{err: err} }

type readyWait struct {
	timeout, attemptTimeout, minInterval, maxInterval time.Duration
}

var defaultReadyWait = readyWait{
	timeout: readyTimeout, attemptTimeout: readyAttemptTimeout, minInterval: readyMinInterval, maxInterval: readyMaxInterval,
}

// waitReady waits for each check in turn, trying it again with growing intervals until it succeeds. Waiting is logged
// at INFO, since it is usual while the host is starting. It returns the error of a check that fails permanently, an
// error once w.timeout has passed for all checks, and ctx.Err() when ctx is done.
func waitReady(ctx context.Context, log *slog.Logger, w readyWait, checks []readyCheck) error {
	deadline := time.Now().Add(w.timeout)
	for _, c := range checks {
		if err := waitOne(ctx, log, w, deadline, c); err != nil {
			return err
		}
	}
	return nil
}

func waitOne(ctx context.Context, log *slog.Logger, w readyWait, deadline time.Time, c readyCheck) error {
	interval := w.minInterval
	started := time.Now()
	for attempt := 1; ; attempt++ {
		err := c.try(ctx, w, deadline)
		if err == nil {
			if attempt > 1 {
				log.Info("ready", "waiting_for", c.name, "waited", time.Since(started).Round(time.Second).String())
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if pe := (*permanentError)(nil); errors.As(err, &pe) {
			return fmt.Errorf("%s: %w", c.name, pe.err)
		}
		left := time.Until(deadline)
		if left <= 0 {
			return fmt.Errorf("%s: not ready after %s: %w", c.name, w.timeout, err)
		}
		wait := min(interval, left)
		log.Info("waiting", "waiting_for", c.name, "attempt", attempt, "retry_in", wait.String(), "error", err.Error())
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		interval = min(interval*2, w.maxInterval)
	}
}

func (c readyCheck) try(ctx context.Context, w readyWait, deadline time.Time) error {
	if c.unbounded {
		return c.check(ctx)
	}
	d := time.Now().Add(w.attemptTimeout)
	if deadline.Before(d) {
		d = deadline
	}
	ctx, cancel := context.WithDeadline(ctx, d)
	defer cancel()
	return c.check(ctx)
}

// vmReadyCheck waits until incus exec reaches the Runner VM. A VM that is stopped is waited for, not started: starting
// it is left to Incus (boot.autostart) and to the person who stopped it.
func vmReadyCheck(instance string, ready func(ctx context.Context) error) readyCheck {
	return readyCheck{name: "the Runner VM " + instance, check: func(ctx context.Context) error {
		err := ready(ctx)
		if errors.Is(err, exec.ErrNotFound) {
			return permanent(err)
		}
		return err
	}}
}

// gitHubReadyCheck waits until the GitHub API gives the App an installation token. A failure to look up or connect is
// waited for; an answer that trying again does not change, such as a failure to authenticate, is not.
func gitHubReadyCheck(ready func(ctx context.Context) error) readyCheck {
	return readyCheck{name: "the GitHub API", check: func(ctx context.Context) error {
		err := ready(ctx)
		if github.Permanent(err) {
			return permanent(err)
		}
		return err
	}}
}

// pullCheck pulls image into the Runner VM. incus exec may reach the VM before the network inside it works, so a failed
// pull is tried again.
func pullCheck(image string, pull func(ctx context.Context, image string) error) readyCheck {
	return readyCheck{name: "the runner image " + image, unbounded: true, check: func(ctx context.Context) error {
		return pull(ctx, image)
	}}
}
