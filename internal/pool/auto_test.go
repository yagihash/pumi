package pool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

// unread is the memory of the approval policies at the start of pumi: no policy has been read yet.
func unread() *approvals { return newApprovals(10 * time.Minute) }

// set makes the installation answer for the policy of repo with policy, or with err if it is not nil.
func (f *fakeInstallation) set(repo, policy string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.policies == nil {
		f.policies = map[string]string{}
	}
	if f.policyErr == nil {
		f.policyErr = map[string]error{}
	}
	f.policies[repo] = policy
	f.policyErr[repo] = err
}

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
	got, err := autoTargets(context.Background(), autoConfig(), inst, unread(), discardLog())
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
	got, err := autoTargets(context.Background(), cfg, inst, unread(), discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"o/other"}; !slices.Equal(repoNames(got), want) {
		t.Fatalf("auto targets %v, want %v", repoNames(got), want)
	}
}

// errUnavailable is an answer of the API that waiting may cure; errNotFound is one that it does not.
var (
	errUnavailable = fmt.Errorf("policy: %w", &github.StatusError{Method: "GET", Path: "/p", StatusCode: 502, Body: "bad gateway"})
	errNotFound    = fmt.Errorf("policy: %w", &github.StatusError{Method: "GET", Path: "/p", StatusCode: 404, Body: "Not Found"})
)

// refreshAt returns the repositories that are auto targets at the time at.
func refreshAt(t *testing.T, cfg *config.Config, inst *fakeInstallation, approved *approvals, at time.Time) []string {
	t.Helper()
	approved.now = func() time.Time { return at }
	got, err := autoTargets(context.Background(), cfg, inst, approved, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	return repoNames(got)
}

func TestAutoTargetsPolicyUnreadable(t *testing.T) {
	cfg := autoConfig()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pub := []string{"o/pub"}

	t.Run("a repository whose policy was never read is not a target", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
		inst.set("o/pub", "", errors.New("connection reset"))
		if got := refreshAt(t, cfg, inst, unread(), start); len(got) != 0 {
			t.Fatalf("auto targets %v, want none", got)
		}
	})

	t.Run("a target is kept for the grace after the last good reading, and no longer", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
		approved := unread()
		inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
		if got := refreshAt(t, cfg, inst, approved, start); !slices.Equal(got, pub) {
			t.Fatalf("auto targets %v, want %v", got, pub)
		}
		inst.set("o/pub", "", errUnavailable)
		for _, after := range []time.Duration{10 * time.Minute, approvalGrace} {
			if got := refreshAt(t, cfg, inst, approved, start.Add(after)); !slices.Equal(got, pub) {
				t.Fatalf("%v after the last good reading: auto targets %v, want the target kept", after, got)
			}
		}
		if got := refreshAt(t, cfg, inst, approved, start.Add(approvalGrace+time.Second)); len(got) != 0 {
			t.Fatalf("after the grace: auto targets %v, want the target removed", got)
		}
		// Once removed, it comes back only with a policy that could be read.
		if got := refreshAt(t, cfg, inst, approved, start.Add(approvalGrace+2*time.Second)); len(got) != 0 {
			t.Fatalf("auto targets %v, want none while the policy cannot be read", got)
		}
		inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
		if got := refreshAt(t, cfg, inst, approved, start.Add(2*approvalGrace)); !slices.Equal(got, pub) {
			t.Fatalf("auto targets %v, want %v once the policy is read again", got, pub)
		}
	})

	t.Run("a good reading starts the grace again", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
		approved := unread()
		inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
		refreshAt(t, cfg, inst, approved, start)
		refreshAt(t, cfg, inst, approved, start.Add(50*time.Minute))
		inst.set("o/pub", "", errUnavailable)
		if got := refreshAt(t, cfg, inst, approved, start.Add(50*time.Minute+approvalGrace)); !slices.Equal(got, pub) {
			t.Fatalf("auto targets %v, want the target kept for the grace after the second reading", got)
		}
	})

	t.Run("an answer that trying again does not change removes the target at once", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
		approved := unread()
		inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
		refreshAt(t, cfg, inst, approved, start)
		inst.set("o/pub", "", errNotFound)
		if got := refreshAt(t, cfg, inst, approved, start.Add(time.Minute)); len(got) != 0 {
			t.Fatalf("auto targets %v, want none after a 404 for the policy", got)
		}
		// The reading from before the 404 is forgotten with it.
		inst.set("o/pub", "", errUnavailable)
		if got := refreshAt(t, cfg, inst, approved, start.Add(2*time.Minute)); len(got) != 0 {
			t.Fatalf("auto targets %v, want none: the policy was not read since the 404", got)
		}
	})

	t.Run("a private repository made public is not kept on a policy that was never read", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub", Private: true}}}
		approved := unread()
		if got := refreshAt(t, cfg, inst, approved, start); !slices.Equal(got, pub) {
			t.Fatalf("auto targets %v, want the private repository %v", got, pub)
		}
		inst.mu.Lock()
		inst.repos = []github.Repository{{FullName: "o/pub"}}
		inst.mu.Unlock()
		inst.set("o/pub", "", errUnavailable)
		if got := refreshAt(t, cfg, inst, approved, start.Add(time.Minute)); len(got) != 0 {
			t.Fatalf("auto targets %v, want none: the repository is public now and its policy was never read", got)
		}
	})

	t.Run("a repository that stopped being a public target starts over", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
		approved := unread()
		inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
		refreshAt(t, cfg, inst, approved, start)
		// It turns private for a refresh, then public again with a policy that cannot be read.
		inst.mu.Lock()
		inst.repos = []github.Repository{{FullName: "o/pub", Private: true}}
		inst.mu.Unlock()
		refreshAt(t, cfg, inst, approved, start.Add(time.Minute))
		inst.mu.Lock()
		inst.repos = []github.Repository{{FullName: "o/pub"}}
		inst.mu.Unlock()
		inst.set("o/pub", "", errUnavailable)
		if got := refreshAt(t, cfg, inst, approved, start.Add(2*time.Minute)); len(got) != 0 {
			t.Fatalf("auto targets %v, want none: the reading is from before the repository was private", got)
		}
	})

	t.Run("a failed listing leaves the readings as they were", func(t *testing.T) {
		inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
		approved := unread()
		inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
		refreshAt(t, cfg, inst, approved, start)
		inst.mu.Lock()
		inst.listErr = errors.New("boom")
		inst.mu.Unlock()
		if _, err := autoTargets(context.Background(), cfg, inst, approved, discardLog()); err == nil {
			t.Fatal("no error from a failed listing")
		}
		inst.mu.Lock()
		inst.listErr = nil
		inst.mu.Unlock()
		inst.set("o/pub", "", errUnavailable)
		if got := refreshAt(t, cfg, inst, approved, start.Add(20*time.Minute)); !slices.Equal(got, pub) {
			t.Fatalf("auto targets %v, want the target kept on the reading from before the failed listing", got)
		}
	})
}

func TestAutoTargetsPolicyUnreadableLogs(t *testing.T) {
	cfg := autoConfig()
	inst := &fakeInstallation{repos: []github.Repository{{FullName: "o/pub"}}}
	approved := unread()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	inst.set("o/pub", github.ApprovalAllExternalContributors, nil)
	refreshAt(t, cfg, inst, approved, start)
	inst.set("o/pub", "", errUnavailable)
	approved.now = func() time.Time { return start.Add(10 * time.Minute) }
	log, buf := jsonLog()
	if _, err := autoTargets(context.Background(), cfg, inst, approved, log); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"msg":"cannot read the approval policy for pull requests from forks; keeping the target on the policy read before"`,
		`"repository":"o/pub"`, `"last_read":"2026-12-01T00:00:00Z"`, `"kept_until":"2026-12-01T01:00:00Z"`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("log lacks %s:\n%s", want, buf.String())
		}
	}
}

// A refresh that comes less often than the grace must not remove a target at its first failed reading.
func TestApprovalGraceCoversOneRefresh(t *testing.T) {
	if got := newApprovals(10 * time.Minute).grace; got != approvalGrace {
		t.Fatalf("grace %v with a refresh every 10 minutes, want %v", got, approvalGrace)
	}
	if got := newApprovals(2 * time.Hour).grace; got != 3*time.Hour {
		t.Fatalf("grace %v with a refresh every 2 hours, want 3h", got)
	}
}

func TestAutoTargetsListError(t *testing.T) {
	inst := &fakeInstallation{listErr: errors.New("boom")}
	if _, err := autoTargets(context.Background(), autoConfig(), inst, unread(), discardLog()); err == nil {
		t.Fatal("no error")
	}
}

func TestWarnLooseTargets(t *testing.T) {
	cfg := &config.Config{Targets: []config.Target{
		{Repository: "o/private", ScaleSet: "a", MaxRunners: 1},
		{Repository: "o/public-ok", ScaleSet: "a", MaxRunners: 1},
		{Repository: "O/Public-Loose", ScaleSet: "a", MaxRunners: 1},
		{Repository: "o/public-loose", ScaleSet: "b", MaxRunners: 1}, // the same repository: checked once
		{Repository: "o/public-unread", ScaleSet: "a", MaxRunners: 1},
		{Repository: "o/not-installed", ScaleSet: "a", MaxRunners: 1},
	}}
	inst := &fakeInstallation{
		repos: []github.Repository{
			{FullName: "o/private", Private: true},
			{FullName: "o/public-ok"},
			{FullName: "o/public-loose"},
			{FullName: "o/public-unread"},
			{FullName: "o/other"}, // not a target of the configuration: not checked here
		},
		policies:  map[string]string{"o/public-ok": github.ApprovalAllExternalContributors, "o/public-loose": "first_time_contributors"},
		policyErr: map[string]error{"o/public-unread": errUnavailable},
	}
	log, buf := jsonLog()
	warnLooseTargets(context.Background(), cfg, inst, log)

	slices.Sort(inst.asked)
	if want := []string{"o/public-loose", "o/public-ok", "o/public-unread"}; !slices.Equal(inst.asked, want) {
		t.Fatalf("asked the policy of %v, want each public repository of the targets once: %v", inst.asked, want)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d records, want one for each of the three repositories to warn about:\n%s", len(lines), buf.String())
	}
	for _, want := range []string{
		`"level":"WARN","msg":"a target is in a public repository that does not require approval for workflows from all outside contributors: a pull request from a fork can run on its runners without approval","repository":"O/Public-Loose","approval_policy":"first_time_contributors","want":"all_external_contributors"`,
		`"level":"WARN","msg":"cannot read the approval policy for pull requests from forks of a target in a public repository","repository":"o/public-unread"`,
		`"level":"WARN","msg":"the App's installation does not list the repository of a target; its approval policy was not checked","repository":"o/not-installed"`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("log lacks %s:\n%s", want, buf.String())
		}
	}
}

func TestWarnLooseTargetsWhenTheListingFails(t *testing.T) {
	cfg := &config.Config{Targets: []config.Target{{Repository: "o/public", ScaleSet: "a", MaxRunners: 1}}}
	inst := &fakeInstallation{listErr: errors.New("boom")}
	log, buf := jsonLog()
	warnLooseTargets(context.Background(), cfg, inst, log)
	if !strings.Contains(buf.String(), `"msg":"cannot list the installation's repositories; the approval policies of the targets were not checked"`) || len(inst.asked) != 0 {
		t.Fatalf("asked=%v log:\n%s", inst.asked, buf.String())
	}
}
