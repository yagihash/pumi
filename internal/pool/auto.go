package pool

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/github"
)

// Installation tells which repositories the App is installed on, and how they approve workflows from forks.
type Installation interface {
	Repositories(ctx context.Context) ([]github.Repository, error)
	ForkPRContributorApproval(ctx context.Context, repository string) (string, error)
}

// autoTargets returns the targets that cfg.AutoTargets makes of the repositories of inst. active tells whether a
// target (by targetKey) is served now: a public repository whose approval policy cannot be read stays a target if it is
// one, and does not become one if it is not. An error listing the repositories is returned as it is; the caller keeps
// the targets it has.
func autoTargets(ctx context.Context, cfg *config.Config, inst Installation, active func(key string) bool, log *slog.Logger) ([]config.Target, error) {
	a := cfg.AutoTargets
	repos, err := inst.Repositories(ctx)
	if err != nil {
		return nil, err
	}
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
			policy, err := inst.ForkPRContributorApproval(ctx, r.FullName)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if active(targetKey(t)) {
					log.Warn("cannot read the approval policy for pull requests from forks; keeping the target until it can be read", "error", err)
				} else {
					log.Warn("auto target skipped: cannot read the approval policy for pull requests from forks", "error", err)
					continue
				}
			} else if policy != github.ApprovalAllExternalContributors {
				log.Warn("auto target skipped: a public repository must require approval of workflows from all outside contributors",
					"approval_policy", policy, "want", github.ApprovalAllExternalContributors)
				continue
			}
		}
		ids[t.ID()] = targetKey(t)
		out = append(out, t)
	}
	return out, nil
}

// targetKey is the pair of repository (compared without regard to case) and scale set that tells targets apart.
func targetKey(t config.Target) string { return strings.ToLower(t.Repository) + "/" + t.ScaleSet }
