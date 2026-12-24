package pool

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/github"
)

// Installation tells which repositories the App is installed on, and how they approve workflows from forks.
type Installation interface {
	Repositories(ctx context.Context) ([]github.Repository, error)
	ForkPRContributorApproval(ctx context.Context, repository string) (string, error)
}

// approvalGrace is how long a public auto target is kept while its approval policy cannot be read, counted from the
// last time pumi read it as the policy it requires: long enough for GitHub's API to fail for a while without the
// target's jobs being cut off, and short enough that a policy loosened meanwhile does not go unnoticed for long.
const approvalGrace = time.Hour

// approvals remembers when the approval policy of each public auto target was last read as the one pumi requires. It is
// what a target is kept on while its policy cannot be read. A repository pumi never read the policy of has no entry: a
// private one (not checked) that was made public, or one that was not a target at the last refresh. It is used by one
// refresh at a time.
type approvals struct {
	grace time.Duration
	now   func() time.Time
	read  map[string]time.Time // by targetKey
}

// newApprovals returns an empty memory for refreshes that come every refresh. A refresh that comes less often than
// approvalGrace still lets one failed reading pass.
func newApprovals(refresh time.Duration) *approvals {
	return &approvals{grace: max(approvalGrace, refresh+refresh/2), now: time.Now, read: map[string]time.Time{}}
}

// autoTargets returns the targets that cfg.AutoTargets makes of the repositories of inst. A public repository is a
// target only while its approval policy is the one pumi requires. If the policy cannot be read for now, the repository
// stays a target for as long as approved allows, and does not become one otherwise; an answer that trying again does
// not change (github.Permanent) is taken as a policy that is not the required one. An error listing the repositories is
// returned as it is, and approved is left as it was; keepUnlisted then says which targets the caller keeps.
func autoTargets(ctx context.Context, cfg *config.Config, inst Installation, approved *approvals, log *slog.Logger) ([]config.Target, error) {
	a := cfg.AutoTargets
	repos, err := inst.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	// The readings this refresh makes or keeps. They replace the old ones at the end, so that a repository that is not
	// a public target now starts without one when it becomes one again.
	read := map[string]time.Time{}
	sort.Slice(repos, func(i, j int) bool { return strings.ToLower(repos[i].FullName) < strings.ToLower(repos[j].FullName) })
	ids := map[string]string{}
	for _, t := range cfg.Targets {
		ids[t.ID()] = targetKey(t)
	}
	var out []config.Target
	for _, r := range repos {
		log := log.With("repository", r.FullName, "scale_set", a.ScaleSet)
		switch {
		case !config.ValidRepository(r.FullName):
			log.Warn("auto target skipped: not an owner/name pumi accepts")
			continue
		case a.Excluded(r.FullName):
			log.Debug("auto target skipped: excluded")
			continue
		case r.Fork:
			log.Debug("auto target skipped: a fork")
			continue
		case r.Archived:
			log.Debug("auto target skipped: archived")
			continue
		case r.Disabled:
			log.Debug("auto target skipped: disabled")
			continue
		case cfg.HasTarget(r.FullName, a.ScaleSet):
			log.Debug("auto target skipped: the targets of the configuration have it")
			continue
		}
		t := a.Target(r.FullName)
		if k, ok := ids[t.ID()]; ok && k != targetKey(t) {
			log.Error("auto target skipped: its ID is that of another target", "id", t.ID(), "other", k)
			continue
		}
		if !r.Private {
			key := targetKey(t)
			at, ok := approved.check(ctx, inst, r.FullName, key, log)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !ok {
				continue
			}
			read[key] = at
		}
		ids[t.ID()] = targetKey(t)
		out = append(out, t)
	}
	approved.read = read
	return out, nil
}

// check reads the approval policy of a public repository. It returns whether the repository may be a target, and when its
// policy was last read as the required one: now, or earlier while the policy cannot be read and the grace lasts.
func (a *approvals) check(ctx context.Context, inst Installation, repository, key string, log *slog.Logger) (time.Time, bool) {
	policy, err := inst.ForkPRContributorApproval(ctx, repository)
	switch {
	case err == nil && policy == github.ApprovalAllExternalContributors:
		return a.now(), true
	case err == nil:
		log.Warn("auto target skipped: a public repository must require approval of workflows from all outside contributors",
			"approval_policy", policy, "want", github.ApprovalAllExternalContributors)
		return time.Time{}, false
	case ctx.Err() != nil:
		return time.Time{}, false
	case github.Permanent(err):
		log.Warn("auto target skipped: the approval policy for pull requests from forks cannot be read, and trying again does not change the answer", "error", err)
		return time.Time{}, false
	}
	at, ok := a.read[key]
	if !ok {
		log.Warn("auto target skipped: cannot read the approval policy for pull requests from forks", "error", err)
		return time.Time{}, false
	}
	if age := a.now().Sub(at); age > a.grace {
		log.Warn("auto target skipped: the approval policy for pull requests from forks could not be read for too long",
			"error", err, "last_read", at.UTC().Format(time.RFC3339), "grace_s", int(a.grace/time.Second))
		return time.Time{}, false
	}
	log.Warn("cannot read the approval policy for pull requests from forks; keeping the target on the policy read before",
		"error", err, "last_read", at.UTC().Format(time.RFC3339), "kept_until", at.Add(a.grace).UTC().Format(time.RFC3339))
	return at, true
}

// keepUnlisted returns the targets of auto (those of the last refresh) that stay targets while the installation's
// repositories cannot be listed. The approval policies of the public ones are checked as at any refresh, so that a
// listing that keeps failing does not keep a target whose policy was loosened. The private ones stay: whether one was made
// public meanwhile is not known without the listing. When ctx is done, it returns auto as it is.
func keepUnlisted(ctx context.Context, auto []config.Target, inst Installation, approved *approvals, log *slog.Logger) []config.Target {
	read := map[string]time.Time{}
	var out []config.Target
	for _, t := range auto {
		key := targetKey(t)
		if _, public := approved.read[key]; public {
			at, ok := approved.check(ctx, inst, t.Repository, key, log.With("repository", t.Repository, "scale_set", t.ScaleSet))
			if ctx.Err() != nil {
				return auto
			}
			if !ok {
				continue
			}
			read[key] = at
		}
		out = append(out, t)
	}
	approved.read = read
	return out
}

// targetKey is the pair of repository (compared without regard to case) and scale set that tells targets apart.
func targetKey(t config.Target) string { return strings.ToLower(t.Repository) + "/" + t.ScaleSet }

// policyCheckInterval is how often pumi reads again the approval policies of the public repositories of `targets`.
const policyCheckInterval = time.Hour

// warnLooseTargets logs a warning for each repository of the targets of the configuration that is public and does not
// require approval for workflows from all outside contributors. A pull request from a fork can change the workflow,
// runs-on included, so without that approval its code runs on pumi's runners. pumi serves such a target all the same:
// `targets` name the repositories one by one, as the operator's choice, where auto_targets take whatever the
// installation has; the warning is there so that the choice is not made unknowingly.
func warnLooseTargets(ctx context.Context, cfg *config.Config, inst Installation, log *slog.Logger) {
	if len(cfg.Targets) == 0 {
		return
	}
	repos, err := inst.Repositories(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("cannot list the installation's repositories; the approval policies of the targets were not checked", "error", err)
		}
		return
	}
	listed := make(map[string]github.Repository, len(repos))
	for _, r := range repos {
		listed[strings.ToLower(r.FullName)] = r
	}
	checked := map[string]bool{}
	for _, t := range cfg.Targets {
		name := strings.ToLower(t.Repository)
		if checked[name] {
			continue
		}
		checked[name] = true
		log := log.With("repository", t.Repository)
		r, ok := listed[name]
		switch {
		case !ok:
			log.Warn("the App's installation does not list the repository of a target; its approval policy was not checked")
			continue
		case r.Private:
			continue
		}
		policy, err := inst.ForkPRContributorApproval(ctx, r.FullName)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Warn("cannot read the approval policy for pull requests from forks of a target in a public repository", "error", err)
		case policy != github.ApprovalAllExternalContributors:
			log.Warn("a target is in a public repository that does not require approval for workflows from all outside contributors: "+
				"a pull request from a fork can run on its runners without approval",
				"approval_policy", policy, "want", github.ApprovalAllExternalContributors)
		}
	}
}
