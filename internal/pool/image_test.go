package pool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yagihash/pumi/internal/attest"
	"github.com/yagihash/pumi/internal/config"
)

const (
	testImage = "ghcr.io/yagihash/pumi-runner:latest"
	testRepo  = "ghcr.io/yagihash/pumi-runner"
)

var (
	digestA = "sha256:" + strings.Repeat("a", 64)
	digestB = "sha256:" + strings.Repeat("b", 64)
)

// fakeVerifier passes the refs in ok and fails the others.
type fakeVerifier struct {
	mu    sync.Mutex
	ok    map[string]bool
	calls []string
}

func (f *fakeVerifier) Verify(_ context.Context, ref string) (attest.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, ref)
	if !f.ok[ref] {
		return attest.Result{}, errors.New("no matching attestation")
	}
	return attest.Result{SignerWorkflow: "https://github.com/yagihash/pumi/.github/workflows/runner-image.yml@refs/heads/main", SourceRef: "refs/heads/main"}, nil
}

// syncBuffer is a log destination safe for the goroutines of a scaler.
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
	var buf syncBuffer
	return slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func TestImageRepository(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io/yagihash/pumi-runner:latest":       "ghcr.io/yagihash/pumi-runner",
		"ghcr.io/yagihash/pumi-runner":              "ghcr.io/yagihash/pumi-runner",
		"ghcr.io/yagihash/pumi-runner@" + digestA:   "ghcr.io/yagihash/pumi-runner",
		"ghcr.io/yagihash/pumi-runner:1@" + digestA: "ghcr.io/yagihash/pumi-runner",
		"localhost:5000/runner:1":                   "localhost:5000/runner",
		"localhost:5000/runner":                     "localhost:5000/runner",
	} {
		if got := imageRepository(in); got != want {
			t.Errorf("imageRepository(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestImageWithoutVerify(t *testing.T) {
	rt := newFakeRuntime()
	rt.digest = digestA
	i := newRunnerImage(testImage, rt, nil, discardLog())
	// Without runner.verify, runners start from runner.image by its tag, as they did before verify existed.
	if img, ok := i.Current(); !ok || img != testImage {
		t.Fatalf("Current = %q, %v", img, ok)
	}
	if err := i.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if img, _ := i.Current(); img != testImage || len(rt.tagged) != 0 {
		t.Fatalf("Current = %q, tagged %v", img, rt.tagged)
	}
	if i.next(time.Hour) != time.Hour {
		t.Fatal("next refresh is not runner.image_refresh_hours")
	}
}

func TestImageVerified(t *testing.T) {
	rt := newFakeRuntime()
	rt.digest = digestA
	v := &fakeVerifier{ok: map[string]bool{testRepo + "@" + digestA: true}}
	log, buf := jsonLog()
	i := newRunnerImage(testImage, rt, v, log)
	if _, ok := i.Current(); ok {
		t.Fatal("an image to use before any is verified")
	}
	if err := i.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := testRepo + "@" + digestA
	if img, ok := i.Current(); !ok || img != want {
		t.Fatalf("Current = %q, %v; want %q", img, ok, want)
	}
	if len(rt.tagged) != 1 || rt.tagged[0] != [2]string{want, testRepo + ":" + VerifiedTag} {
		t.Fatalf("tagged %v", rt.tagged)
	}
	if !strings.Contains(buf.String(), `"msg":"runner image verified"`) || !strings.Contains(buf.String(), digestA) {
		t.Fatalf("log: %s", buf.String())
	}

	// The same digest again is not verified again.
	if err := i.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(v.calls) != 1 {
		t.Fatalf("verified %d times, want 1", len(v.calls))
	}
}

// A new image that fails verification is not used: runners keep starting from the digest verified before, and the
// failure is logged as an error.
func TestImageNotVerifiedKeepsPrevious(t *testing.T) {
	rt := newFakeRuntime()
	rt.digest = digestA
	v := &fakeVerifier{ok: map[string]bool{testRepo + "@" + digestA: true}}
	log, buf := jsonLog()
	i := newRunnerImage(testImage, rt, v, log)
	if err := i.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	rt.digest = digestB
	err := i.refresh(context.Background())
	if err == nil {
		t.Fatal("an image without a valid attestation was accepted")
	}
	i.logFailure(err)
	if img, ok := i.Current(); !ok || img != testRepo+"@"+digestA {
		t.Fatalf("Current = %q, %v; want the digest verified before", img, ok)
	}
	if len(rt.tagged) != 1 {
		t.Fatalf("tagged an image that failed verification: %v", rt.tagged)
	}
	out := buf.String()
	if !strings.Contains(out, `"level":"ERROR","msg":"runner image not verified; runners keep starting from the image verified before"`) || !strings.Contains(out, digestB) {
		t.Fatalf("log: %s", out)
	}

	// A scaler starts its runners from the digest verified before.
	s, _, srt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "x", MinIdle: 1, MaxRunners: 1}, NewCapacity(1))
	s.images = i
	s.Reconcile(context.Background())
	if len(srt.images) != 1 {
		t.Fatalf("started %d runners, want 1", len(srt.images))
	}
	for _, img := range srt.images {
		if img != testRepo+"@"+digestA {
			t.Fatalf("runner started from %q", img)
		}
	}
}

// The attestation of a multi-platform image is about its index, a digest podman knows beside the one it pulled.
func TestImageVerifiedByIndexDigest(t *testing.T) {
	rt := newFakeRuntime()
	rt.digest, rt.moreDigests = digestA, []string{digestB}
	v := &fakeVerifier{ok: map[string]bool{testRepo + "@" + digestB: true}}
	i := newRunnerImage(testImage, rt, v, discardLog())
	if err := i.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if img, _ := i.Current(); img != testRepo+"@"+digestB {
		t.Fatalf("Current = %q", img)
	}
	if !slices.Equal(v.calls, []string{testRepo + "@" + digestA, testRepo + "@" + digestB}) {
		t.Fatalf("verified %v", v.calls)
	}
	// Unchanged: one of its digests is the one verified.
	if err := i.refresh(context.Background()); err != nil || len(v.calls) != 2 {
		t.Fatalf("refresh: %v, verified %v", err, v.calls)
	}
}

// A pull that fails keeps the image verified before as well.
func TestImagePullFailsKeepsPrevious(t *testing.T) {
	rt := newFakeRuntime()
	rt.digest = digestA
	v := &fakeVerifier{ok: map[string]bool{testRepo + "@" + digestA: true}}
	i := newRunnerImage(testImage, rt, v, discardLog())
	if err := i.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	rt.pullErr = errors.New("registry down")
	if err := i.refresh(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if img, _ := i.Current(); img != testRepo+"@"+digestA {
		t.Fatalf("Current = %q", img)
	}
}

// When no image can be verified at the start, pumi keeps running without runners: jobs wait in the queue, and the
// image is tried again sooner than runner.image_refresh_hours.
func TestNoVerifiedImageAtStart(t *testing.T) {
	rt := newFakeRuntime()
	rt.digest = digestB
	v := &fakeVerifier{}
	log, buf := jsonLog()
	m := &Manager{
		cfg: &config.Config{Runner: config.Runner{Image: testImage, Verify: &config.Verify{Repository: "yagihash/pumi", SignerWorkflow: "yagihash/pumi/.github/workflows/runner-image.yml"}}},
		rt:  rt, log: log,
	}
	m.images = newRunnerImage(testImage, rt, v, log)
	if err := m.pullImage(context.Background()); err != nil {
		t.Fatalf("pumi stops when the image cannot be verified: %v", err)
	}
	if !strings.Contains(buf.String(), `"level":"ERROR","msg":"no verified runner image`) {
		t.Fatalf("log: %s", buf.String())
	}
	// Retries come soon after the start, then less often, and do not wait for image_refresh_hours.
	var waits []time.Duration
	for range 7 {
		waits = append(waits, m.images.next(24*time.Hour))
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, imageRetryMax, imageRetryMax}
	if !slices.Equal(waits, want) {
		t.Fatalf("retries in %v, want %v", waits, want)
	}

	capacity := NewCapacity(2)
	s, c, srt, _ := newTestScaler(t, config.Target{Repository: "o/r", ScaleSet: "x", MinIdle: 1, MaxRunners: 2}, capacity)
	s.images = m.images
	s.Reconcile(context.Background())
	if len(srt.containers) != 0 || c.nextID != 0 || capacity.Used() != 0 {
		t.Fatalf("a runner started without a verified image: containers %v, used %d", srt.containers, capacity.Used())
	}

	// Once an image is verified, the next reconcile starts the runners.
	v.ok = map[string]bool{testRepo + "@" + digestB: true}
	if err := m.images.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Reconcile(context.Background())
	if len(srt.containers) != 1 {
		t.Fatalf("containers %v after the image was verified", srt.containers)
	}
	if got := m.images.next(24 * time.Hour); got != 24*time.Hour {
		t.Fatalf("next refresh in %v, want image_refresh_hours", got)
	}
}

// Without runner.verify, a pull that fails at the start stops pumi, as before.
func TestPullFailsAtStartWithoutVerify(t *testing.T) {
	rt := newFakeRuntime()
	rt.pullErr = errors.New("registry down")
	w := fastReadyWait
	w.timeout = 50 * time.Millisecond
	m := &Manager{cfg: &config.Config{Runner: config.Runner{Image: testImage}}, rt: rt, log: discardLog(), ready: &w}
	m.images = newRunnerImage(testImage, rt, nil, discardLog())
	if err := m.pullImage(context.Background()); err == nil || !strings.Contains(err.Error(), "registry down") {
		t.Fatalf("err = %v, want the pull's error after the wait", err)
	}
}

func TestImageDigestFails(t *testing.T) {
	rt := newFakeRuntime()
	rt.digestErr = errors.New("no digest")
	v := &fakeVerifier{}
	i := newRunnerImage(testImage, rt, v, discardLog())
	if err := i.refresh(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if len(v.calls) != 0 {
		t.Fatal("verified without a digest")
	}
}
