package pool

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/state"
)

// testKeyFile writes an App key to a file, for github_app.private_key_file, and returns its path.
func testKeyFile(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.pem")
	b := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// stoppedVM is a runtime whose Runner VM never gets ready. tried is closed at the first try to reach it.
type stoppedVM struct {
	*fakeRuntime
	once  sync.Once
	tried chan struct{}
}

func (r *stoppedVM) Ready(context.Context) error {
	r.once.Do(func() { close(r.tried) })
	return errors.New("Error: Instance is not running")
}

// A drain (the first SIGTERM) while pumi waits on start for the Runner VM ends the wait: pumi has started nothing, and
// stops without an error.
func TestRunStopsWhenDrainedWhileWaitingOnStart(t *testing.T) {
	rt := &stoppedVM{fakeRuntime: newFakeRuntime(), tried: make(chan struct{})}
	log, buf := jsonLog()
	m := &Manager{
		cfg: &config.Config{
			GitHubApp:  config.GitHubApp{ClientID: "Iv23test", InstallationID: 1, PrivateKeyFile: testKeyFile(t)},
			Incus:      config.Incus{Instance: "vm"},
			Runner:     config.Runner{Image: "img"},
			MaxRunners: 1,
		},
		rt: rt, store: &fakeStore{recs: map[string]state.Runner{}}, cap: NewCapacity(1), log: log,
		clients: map[string]*scaleset.Client{},
		// Without the drain, the wait would go on for an hour.
		ready: &readyWait{timeout: time.Hour, attemptTimeout: time.Second, minInterval: time.Millisecond, maxInterval: 5 * time.Millisecond},
	}
	m.targets = newTargetSet(m, log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	drain := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx, drain) }()
	select {
	case <-rt.tried:
	case <-time.After(5 * time.Second):
		t.Fatal("pumi did not wait for the Runner VM")
	}
	close(drain)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want no error from a stop during the wait", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not end the wait on start")
	}
	if !strings.Contains(buf.String(), `"msg":"stopped while waiting for the Runner VM and GitHub"`) {
		t.Fatalf("log:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Fatalf("a stop during the wait logged an ERROR:\n%s", buf.String())
	}
}

// fakeSession records what the context of Close was like while the call ran.
type fakeSession struct {
	called  bool
	ctxErr  error
	left    time.Duration
	bounded bool
	err     error
}

func (f *fakeSession) Close(ctx context.Context) error {
	f.called = true
	f.ctxErr = ctx.Err()
	if d, ok := ctx.Deadline(); ok {
		f.bounded = true
		f.left = time.Until(d)
	}
	return f.err
}

// The message session is deleted after the context of its listener is done, in a time of its own.
func TestCloseSessionHasItsOwnTime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	log, buf := jsonLog()
	sess := &fakeSession{err: errors.New("boom")}
	closeSession(ctx, sess, log)
	if !sess.called || sess.ctxErr != nil {
		t.Fatalf("called=%v context error=%v, want the session deleted with a context that is not done", sess.called, sess.ctxErr)
	}
	if !sess.bounded || sess.left > sessionCloseTimeout || sess.left < sessionCloseTimeout-5*time.Second {
		t.Fatalf("the deleting may take %v (deadline: %v), want %v", sess.left, sess.bounded, sessionCloseTimeout)
	}
	if !strings.Contains(buf.String(), `"level":"WARN","msg":"close message session","error":"boom"`) {
		t.Fatalf("log lacks the failed close:\n%s", buf.String())
	}
}

type fakeScaleSets struct {
	ss  *scaleset.RunnerScaleSet
	err error
}

func (f fakeScaleSets) GetRunnerScaleSet(context.Context, int, string) (*scaleset.RunnerScaleSet, error) {
	return f.ss, f.err
}

func TestScaleSetGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  fakeScaleSets
		want bool
	}{
		{"still there", fakeScaleSets{ss: &scaleset.RunnerScaleSet{ID: 7}}, false},
		{"deleted", fakeScaleSets{}, true},
		{"deleted and made again", fakeScaleSets{ss: &scaleset.RunnerScaleSet{ID: 8}}, true},
		// GitHub is down, or the App lost the repository: nothing is known, and the runners are kept.
		{"lookup failed", fakeScaleSets{err: errors.New("boom")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scaleSetGone(t.Context(), tc.got, "pumi-small", 7); got != tc.want {
				t.Fatalf("scaleSetGone = %v, want %v", got, tc.want)
			}
		})
	}
}

// The listener of a target is started again when it fails. Only when it failed a few times in a row does pumi look
// whether the scale set is gone, and it gives up the target as it is only then.
func TestListenUntilGone(t *testing.T) {
	log, buf := jsonLog()
	var calls, asked, askedAfter int
	gone := false
	once := func(context.Context) error {
		calls++
		return errors.New("no session")
	}
	isGone := func(context.Context) bool {
		if asked == 0 {
			askedAfter = calls
		}
		asked++
		// Still there at first: the failures are of another kind, and the listener is started again.
		if asked >= 3 {
			gone = true
		}
		return gone
	}
	if !listenUntilGone(t.Context(), log, time.Millisecond, 2*time.Millisecond, once, isGone) {
		t.Fatal("listenUntilGone = false, want true once the scale set is gone")
	}
	if askedAfter != goneAfterFailures || asked != 3 || calls != goneAfterFailures+2 {
		t.Fatalf("looked for the scale set first after %d failures, %d times in all, with %d listeners started; want %d, 3 and %d",
			askedAfter, asked, calls, goneAfterFailures, goneAfterFailures+2)
	}
	out := buf.String()
	if strings.Count(out, `"msg":"listener stopped; restarting"`) != calls || !strings.Contains(out, `"msg":"the scale set is gone on GitHub`) {
		t.Fatalf("log:\n%s", out)
	}
}

func TestListenUntilGoneEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	once := func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}
	gone := func(context.Context) bool {
		t.Error("looked for the scale set although the listener ended with its context")
		return true
	}
	if listenUntilGone(ctx, discardLog(), time.Hour, time.Hour, once, gone) {
		t.Fatal("listenUntilGone = true for a listener that was told to stop")
	}
}

// countedList is a runtime that counts how often the containers are listed.
type countedList struct {
	*fakeRuntime
	mu    sync.Mutex
	lists int
}

func (f *countedList) List(ctx context.Context, target string) ([]string, error) {
	f.mu.Lock()
	f.lists++
	f.mu.Unlock()
	return f.fakeRuntime.List(ctx, target)
}

func (f *countedList) listed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// A slot of the shared cap that comes free wakes every target. The one that waits for it starts its runner, and none
// lists its containers for that: each list is a command in the Runner VM, for each target, at the end of each job.
func TestFreedSlotStartsTheWaitingRunnerWithoutAList(t *testing.T) {
	capacity := NewCapacity(1)
	if !capacity.TryAcquire() {
		t.Fatal("could not take the only slot")
	}
	rt := &countedList{fakeRuntime: newFakeRuntime()}
	st := &fakeStore{recs: map[string]state.Runner{}}
	target := config.Target{Repository: "o/r", ScaleSet: "a", MinIdle: 1, MaxRunners: 1}
	s := NewScaler(target, config.Runner{Image: "img", PidsLimit: 10}, 7, &fakeClient{}, rt, st, capacity, discardLog())
	m := &Manager{cap: capacity, log: discardLog()}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.reconcileLoop(ctx, &targetRun{t: target, scaler: s, log: discardLog()})
	}()
	defer func() {
		cancel()
		<-done
	}()

	capacity.Release()
	waitFor(t, "the runner that waited for the slot", func() bool {
		if idle, _ := s.Counts(); idle == 1 {
			return true
		}
		// The loop may not have been waiting yet when the slot came free: free one again.
		if capacity.TryAcquire() {
			capacity.Release()
		}
		return false
	})
	if n := rt.listed(); n != 0 {
		t.Fatalf("the containers were listed %d times, want none before the next tick", n)
	}
}
