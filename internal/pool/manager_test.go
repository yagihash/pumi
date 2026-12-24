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
