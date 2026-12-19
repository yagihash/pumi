package pool

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/github"
)

type fakeInstallation struct {
	mu        sync.Mutex
	repos     []github.Repository
	listErr   error
	policies  map[string]string
	policyErr map[string]error
	asked     []string
}

func (f *fakeInstallation) Repositories(context.Context) ([]github.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.repos), f.listErr
}

func (f *fakeInstallation) ForkPRContributorApproval(_ context.Context, repo string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, repo)
	if err := f.policyErr[repo]; err != nil {
		return "", err
	}
	return f.policies[repo], nil
}

func autoConfig() *config.Config {
	return &config.Config{
		MaxRunners: 4,
		Targets:    []config.Target{{Repository: "o/static", ScaleSet: "pumi-small", MinIdle: 1, MaxRunners: 3}},
		AutoTargets: config.AutoTargets{
			Enabled: true, ScaleSet: "pumi-small", MaxRunners: 2, RefreshMinutes: 10,
			Exclude: []string{"o/Excluded"},
		},
	}
}

func repoNames(ts []config.Target) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Repository)
	}
	return out
}

func none(string) bool { return false }

func TestAutoTargetsSelection(t *testing.T) {
	inst := &fakeInstallation{
		repos: []github.Repository{
			{FullName: "o/private", Private: true},
			{FullName: "o/public-ok"},
			{FullName: "o/public-loose"},
			{FullName: "o/public-first-time"},
			{FullName: "o/excluded", Private: true},
			{FullName: "o/fork", Private: true, Fork: true},
			{FullName: "o/archived", Private: true, Archived: true},
			{FullName: "o/disabled", Private: true, Disabled: true},
			{FullName: "o/static", Private: true},
		},
		policies: map[string]string{
			"o/public-ok":         github.ApprovalAllExternalContributors,
			"o/public-loose":      "first_time_contributors_new_to_github",
			"o/public-first-time": "first_time_contributors",
		},
	}
	got, err := autoTargets(context.Background(), autoConfig(), inst, none, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"o/private", "o/public-ok"}; !slices.Equal(repoNames(got), want) {
		t.Fatalf("auto targets %v, want %v", repoNames(got), want)
	}
	for _, tg := range got {
		if tg.ScaleSet != "pumi-small" || tg.MaxRunners != 2 || tg.MinIdle != 0 {
			t.Fatalf("target %+v does not take the settings of auto_targets", tg)
		}
	}
	slices.Sort(inst.asked)
	if want := []string{"o/public-first-time", "o/public-loose", "o/public-ok"}; !slices.Equal(inst.asked, want) {
		t.Fatalf("asked the policy of %v, want only the public candidates %v", inst.asked, want)
	}
}

func TestAutoTargetsTargetsOverride(t *testing.T) {
	cfg := autoConfig()
	cfg.Targets = append(cfg.Targets, config.Target{Repository: "O/Other", ScaleSet: "tuna-test", MaxRunners: 1})
	inst := &fakeInstallation{repos: []github.Repository{
		{FullName: "o/static", Private: true}, // has pumi-small in targets: the target of the configuration wins
		{FullName: "o/other", Private: true},  // has another scale set in targets: still gets pumi-small
	}}
	got, err := autoTargets(context.Background(), cfg, inst, none, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"o/other"}; !slices.Equal(repoNames(got), want) {
		t.Fatalf("auto targets %v, want %v", repoNames(got), want)
	}
}

func TestAutoTargetsPolicyUnreadable(t *testing.T) {
	inst := &fakeInstallation{
		repos:     []github.Repository{{FullName: "o/pub"}},
		policyErr: map[string]error{"o/pub": errors.New("502")},
	}
	cfg := autoConfig()
	got, err := autoTargets(context.Background(), cfg, inst, none, discardLog())
	if err != nil || len(got) != 0 {
		t.Fatalf("a new public repository whose policy is unknown: got %v, %v; want no target", repoNames(got), err)
	}
	active := func(key string) bool { return key == targetKey(cfg.AutoTargets.Target("o/pub")) }
	got, err = autoTargets(context.Background(), cfg, inst, active, discardLog())
	if err != nil || len(got) != 1 {
		t.Fatalf("a served public repository whose policy is unknown for now: got %v, %v; want it kept", repoNames(got), err)
	}
}

func TestAutoTargetsListError(t *testing.T) {
	inst := &fakeInstallation{listErr: errors.New("boom")}
	if _, err := autoTargets(context.Background(), autoConfig(), inst, none, discardLog()); err == nil {
		t.Fatal("no error")
	}
}
