package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/actions/scaleset"

	"github.com/yagihash/pumi/internal/config"
)

// DeleteRequest names a scale set to delete from GitHub.
type DeleteRequest struct {
	Repository string
	ScaleSet   string
	Force      bool
}

var (
	ErrScaleSetInConfig  = errors.New("the scale set is a target in the configuration")
	ErrScaleSetNotFound  = errors.New("the scale set does not exist")
	ErrScaleSetInUse     = errors.New("the scale set has a listener (a message session)")
	ErrRunnersRegistered = errors.New("the scale set has registered runners")
	ErrRunnersUnknown    = errors.New("the number of registered runners is unknown")
)

// Validate checks the arguments, and refuses a scale set that cfg serves (pumi.service uses it).
func (r DeleteRequest) Validate(cfg *config.Config) error {
	var errs []error
	if !config.ValidRepository(r.Repository) {
		errs = append(errs, fmt.Errorf("-repository must be owner/name: %q", r.Repository))
	}
	if !config.ValidScaleSet(r.ScaleSet) {
		errs = append(errs, fmt.Errorf("-scale-set must be lower-case letters, digits and '-', at most 40: %q", r.ScaleSet))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if cfg.HasTarget(r.Repository, r.ScaleSet) {
		return fmt.Errorf("%w: remove the target from the configuration and restart pumi first: %s %s", ErrScaleSetInConfig, r.Repository, r.ScaleSet)
	}
	return nil
}

// ScaleSetDeleter is the part of the scaleset client that DeleteScaleSet uses.
type ScaleSetDeleter interface {
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	// RegisteredRunners returns the number of runners registered to the scale set, and false when it is not known.
	// It holds the scale set until release is called, so that no listener takes it before the delete.
	RegisteredRunners(ctx context.Context, ss *scaleset.RunnerScaleSet) (n int, known bool, release func(), err error)
	DeleteRunnerScaleSet(ctx context.Context, scaleSetID int) error
}

// DeleteScaleSet deletes the scale set of req.Repository named req.ScaleSet. Call req.Validate first.
// Without req.Force it refuses a scale set with registered runners, or with a number of them it cannot learn.
func DeleteScaleSet(ctx context.Context, d ScaleSetDeleter, req DeleteRequest, log *slog.Logger) (*scaleset.RunnerScaleSet, error) {
	ss, err := d.GetRunnerScaleSet(ctx, defaultRunnerGroupID, req.ScaleSet)
	if err != nil {
		return nil, fmt.Errorf("get the scale set: %w", err)
	}
	if ss == nil {
		return nil, fmt.Errorf("%w: %s %s", ErrScaleSetNotFound, req.Repository, req.ScaleSet)
	}
	log = log.With("repository", req.Repository, "scale_set", ss.Name, "scale_set_id", ss.ID)

	n, known, release, err := d.RegisteredRunners(ctx, ss)
	if err != nil {
		return ss, err
	}
	defer release()
	switch {
	case !known && !req.Force:
		return ss, fmt.Errorf("%w; use -force to delete it anyway", ErrRunnersUnknown)
	case !known:
		log.Warn("deleting a scale set whose registered runners are unknown (-force)")
	case n > 0 && !req.Force:
		return ss, fmt.Errorf("%w: %d; use -force to delete it anyway", ErrRunnersRegistered, n)
	case n > 0:
		log.Warn("deleting a scale set with registered runners (-force)", "runners", n)
	}

	if err := d.DeleteRunnerScaleSet(ctx, ss.ID); err != nil {
		return ss, fmt.Errorf("delete the scale set: %w", err)
	}
	log.Info("scale set deleted")
	return ss, nil
}

// NewClientDeleter returns a ScaleSetDeleter for the scale sets of repository, with the App and the key of cfg.
func NewClientDeleter(cfg *config.Config, repository, version, commit string, log *slog.Logger) (ScaleSetDeleter, error) {
	key, err := cfg.PrivateKey()
	if err != nil {
		return nil, err
	}
	c, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: config.Target{Repository: repository}.GitHubConfigURL(),
		GitHubAppAuth: scaleset.GitHubAppAuth{
			ClientID:       cfg.GitHubApp.ClientID,
			InstallationID: cfg.GitHubApp.InstallationID,
			PrivateKey:     key,
		},
		SystemInfo: scaleset.SystemInfo{System: "pumi", Version: version, CommitSHA: commit, Subsystem: "delete-scale-set"},
	})
	if err != nil {
		return nil, fmt.Errorf("client for %s: %w", repository, err)
	}
	owner, err := os.Hostname()
	if err != nil || owner == "" {
		owner = "pumi"
	}
	return &clientDeleter{Client: c, owner: owner + "-delete-scale-set", log: log}, nil
}

type clientDeleter struct {
	*scaleset.Client
	owner string
	log   *slog.Logger
}

// RegisteredRunners reads the statistics from a message session of its own. GitHub allows one session per scale set, so
// the session also tells whether a listener holds the scale set, and keeps listeners away until release closes it.
func (c *clientDeleter) RegisteredRunners(ctx context.Context, ss *scaleset.RunnerScaleSet) (int, bool, func(), error) {
	session, err := c.MessageSessionClient(ctx, ss.ID, c.owner)
	if err != nil {
		if errors.Is(err, scaleset.ConflictError) {
			return 0, false, nil, fmt.Errorf("%w; stop the process that listens on it first: %w", ErrScaleSetInUse, err)
		}
		return 0, false, nil, fmt.Errorf("open a message session: %w", err)
	}
	// The session is held through the delete, and closed only after it, so that no listener takes the scale set
	// between the check and the delete. The delete removes the session with the scale set, so the close then fails.
	release := func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCloseTimeout)
		defer cancel()
		if err := session.Close(cctx); err != nil && !sessionGone(err) {
			c.log.Warn("close the message session", "error", err)
		}
	}
	stats := session.Session().Statistics
	if stats == nil {
		stats = ss.Statistics
	}
	if stats == nil {
		return 0, false, release, nil
	}
	return stats.TotalRegisteredRunners, true, release, nil
}

// sessionGone tells whether err from closing a message session says that the session no longer exists. After the scale
// set is deleted GitHub answers 400 with RunnerScaleSetSessionExpiredException; scaleset does not export the exception,
// so its name is matched in the message.
func sessionGone(err error) bool {
	if errors.Is(err, scaleset.NotFoundError) {
		return true
	}
	return errors.Is(err, scaleset.BadRequestError) && strings.Contains(err.Error(), "RunnerScaleSetSessionExpiredException")
}
