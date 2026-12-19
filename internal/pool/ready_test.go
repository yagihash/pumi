package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yagihash/pumi/internal/github"
)

var fastReadyWait = readyWait{timeout: 5 * time.Second, attemptTimeout: time.Second, minInterval: time.Millisecond, maxInterval: 5 * time.Millisecond}

// syncBuffer is a bytes.Buffer safe for the logger.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func jsonLog() (*slog.Logger, *syncBuffer) {
	b := &syncBuffer{}
	return slog.New(slog.NewJSONHandler(b, nil)), b
}

// failing returns a check that fails n times with err and then succeeds.
func failing(n int, err error) (func(context.Context) error, *atomic.Int32) {
	var calls atomic.Int32
	return func(context.Context) error {
		if int(calls.Add(1)) <= n {
			return err
		}
		return nil
	}, &calls
}

func TestWaitReadyWaitsForTheVM(t *testing.T) {
	vm, vmCalls := failing(3, errors.New("incus exec pumi-runner -- true: exit status 1: Error: Instance is not running"))
	gh, ghCalls := failing(0, nil)
	log, buf := jsonLog()
	err := waitReady(context.Background(), log, fastReadyWait, []readyCheck{vmReadyCheck("pumi-runner", vm), gitHubReadyCheck(gh)})
	if err != nil {
		t.Fatal(err)
	}
	if vmCalls.Load() != 4 || ghCalls.Load() != 1 {
		t.Fatalf("calls: vm=%d github=%d, want 4 and 1", vmCalls.Load(), ghCalls.Load())
	}
	out := buf.String()
	if strings.Contains(out, `"level":"ERROR"`) || strings.Contains(out, `"level":"WARN"`) {
		t.Fatalf("waiting logged above INFO:\n%s", out)
	}
	if n := strings.Count(out, `"msg":"waiting","waiting_for":"the Runner VM pumi-runner"`); n != 3 {
		t.Fatalf("logged %d waits for the VM, want 3:\n%s", n, out)
	}
	if !strings.Contains(out, `"msg":"ready","waiting_for":"the Runner VM pumi-runner"`) {
		t.Fatalf("did not log that the VM is ready:\n%s", out)
	}
}

func TestWaitReadyWaitsForGitHub(t *testing.T) {
	vm, _ := failing(0, nil)
	lookup := fmt.Errorf("installation token: %w", errors.New(`dial tcp: lookup api.github.com on 127.0.0.53:53: server misbehaving`))
	gh, ghCalls := failing(2, lookup)
	// A server error is waited for too.
	var calls atomic.Int32
	server := func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			return &github.StatusError{Method: "POST", Path: "/app/installations/1/access_tokens", StatusCode: 503}
		}
		return gh(ctx)
	}
	log, buf := jsonLog()
	if err := waitReady(context.Background(), log, fastReadyWait, []readyCheck{vmReadyCheck("vm", vm), gitHubReadyCheck(server)}); err != nil {
		t.Fatal(err)
	}
	if ghCalls.Load() != 3 {
		t.Fatalf("github tried %d times after the server error, want 3", ghCalls.Load())
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Fatalf("waiting logged an ERROR:\n%s", buf.String())
	}
}

func TestWaitReadyFailsAtOnceWhenGitHubRefusesTheApp(t *testing.T) {
	for _, code := range []int{401, 403, 404} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			vm, _ := failing(0, nil)
			gh, calls := failing(100, fmt.Errorf("installation token: %w", &github.StatusError{Method: "POST", Path: "/app/installations/1/access_tokens", StatusCode: code}))
			err := waitReady(context.Background(), discardLog(), fastReadyWait, []readyCheck{vmReadyCheck("vm", vm), gitHubReadyCheck(gh)})
			var se *github.StatusError
			if !errors.As(err, &se) || se.StatusCode != code {
				t.Fatalf("err = %v, want the status error %d", err, code)
			}
			if calls.Load() != 1 {
				t.Fatalf("tried %d times, want 1", calls.Load())
			}
		})
	}
}

func TestWaitReadyFailsAtOnceWithoutIncus(t *testing.T) {
	vm, calls := failing(100, fmt.Errorf("incus exec vm: %w", exec.ErrNotFound))
	err := waitReady(context.Background(), discardLog(), fastReadyWait, []readyCheck{vmReadyCheck("vm", vm)})
	if !errors.Is(err, exec.ErrNotFound) || calls.Load() != 1 {
		t.Fatalf("err = %v after %d tries, want exec.ErrNotFound after 1", err, calls.Load())
	}
}

func TestWaitReadyGivesUpAfterTheTimeout(t *testing.T) {
	vm, _ := failing(0, nil)
	gh, calls := failing(1<<30, errors.New("dial tcp: lookup api.github.com: server misbehaving"))
	w := fastReadyWait
	w.timeout = 50 * time.Millisecond
	started := time.Now()
	err := waitReady(context.Background(), discardLog(), w, []readyCheck{vmReadyCheck("vm", vm), gitHubReadyCheck(gh)})
	if err == nil || !strings.Contains(err.Error(), "the GitHub API: not ready after 50ms") || !strings.Contains(err.Error(), "server misbehaving") {
		t.Fatalf("err = %v, want a timeout with the last error", err)
	}
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("gave up after %s", d)
	}
	if calls.Load() < 2 {
		t.Fatalf("tried %d times, want more", calls.Load())
	}
}

func TestWaitReadyBoundsAnAttemptThatHangs(t *testing.T) {
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	w := fastReadyWait
	w.timeout = 100 * time.Millisecond
	w.attemptTimeout = 20 * time.Millisecond
	err := waitReady(context.Background(), discardLog(), w, []readyCheck{vmReadyCheck("vm", hang)})
	if err == nil || !strings.Contains(err.Error(), "not ready after") {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

func TestWaitReadyStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	vm := func(context.Context) error {
		if calls.Add(1) == 2 {
			cancel() // SIGTERM while waiting
		}
		return errors.New("Error: VM agent isn't currently running")
	}
	w := fastReadyWait
	w.timeout = time.Hour
	done := make(chan error, 1)
	go func() { done <- waitReady(ctx, discardLog(), w, []readyCheck{vmReadyCheck("vm", vm)}) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop when canceled")
	}
}

func TestWaitReadyStopsWhenCanceledBetweenTries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	vm, calls := failing(1<<30, errors.New("Error: Instance is not running"))
	w := fastReadyWait
	w.timeout = time.Hour
	w.minInterval, w.maxInterval = time.Hour, time.Hour
	done := make(chan error, 1)
	go func() { done <- waitReady(ctx, discardLog(), w, []readyCheck{vmReadyCheck("vm", vm)}) }()
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop when canceled")
	}
}

func TestPullCheckIsTriedAgainWithoutAnAttemptLimit(t *testing.T) {
	var calls atomic.Int32
	pull := func(ctx context.Context, image string) error {
		if image != "img:1" {
			t.Errorf("pulled %q", image)
		}
		if _, ok := ctx.Deadline(); ok {
			t.Error("a pull has a deadline")
		}
		if calls.Add(1) == 1 {
			return errors.New("Error: initializing source docker://img:1: dial tcp: lookup ghcr.io: Temporary failure in name resolution")
		}
		return nil
	}
	if err := waitReady(context.Background(), discardLog(), fastReadyWait, []readyCheck{pullCheck("img:1", pull)}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("pulled %d times, want 2", calls.Load())
	}
}
