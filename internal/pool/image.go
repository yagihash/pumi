package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yagihash/pumi/internal/attest"
)

const (
	// VerifiedTag is the tag pumi puts on the image it verified last, in the repository of runner.image. It keeps a
	// name on that image when a later pull moves the tag of runner.image to an image that fails verification, so that
	// podman still finds it by <repository>@<digest>, and podman image prune leaves it.
	VerifiedTag = "pumi-verified"

	// While pumi has no image verified, it tries again to pull and verify one after imageRetryMin, then twice as long
	// each time, up to imageRetryMax.
	imageRetryMin = 30 * time.Second
	imageRetryMax = 10 * time.Minute
)

// ImageSource tells the image runners start from. ok is false while there is none to use: runner.verify is set and
// no image has been verified yet.
type ImageSource interface {
	Current() (image string, ok bool)
}

// fixedImage is the image of runner.image, used as it is.
type fixedImage string

func (f fixedImage) Current() (string, bool) { return string(f), true }

type imageRuntime interface {
	Pull(ctx context.Context, image string) error
	Digests(ctx context.Context, image, repository string) ([]string, error)
	Tag(ctx context.Context, image, tag string) error
}

// Verifier verifies the build provenance of an image named by its digest (<repository>@sha256:<hex>).
type Verifier interface {
	Verify(ctx context.Context, ref string) (attest.Result, error)
}

// runnerImage pulls runner.image and, with runner.verify, verifies the build provenance of the digest it pulled.
// Runners start from <repository>@<digest> of the last digest verified; an image that fails verification is not
// used, and the one verified before stays in use.
type runnerImage struct {
	image    string
	repo     string
	rt       imageRuntime
	verifier Verifier // nil without runner.verify
	log      *slog.Logger

	mu      sync.Mutex
	current string // what runners start from; "" while none is verified
	digest  string // the digest verified last
	retries int    // the retries so far while none is verified
}

func newRunnerImage(image string, rt imageRuntime, verifier Verifier, log *slog.Logger) *runnerImage {
	i := &runnerImage{image: image, repo: imageRepository(image), rt: rt, verifier: verifier, log: log}
	if verifier == nil {
		i.current = image
	}
	return i
}

// imageRepository returns image without its tag or digest.
func imageRepository(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

// Current implements ImageSource.
func (i *runnerImage) Current() (string, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.current, i.current != ""
}

func (i *runnerImage) verified() (current, digest string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.current, i.digest
}

// refresh pulls the image and, with a verifier, verifies the digest it pulled. It returns an error when the image
// could not be pulled or verified; the image used before stays in use.
func (i *runnerImage) refresh(ctx context.Context) error {
	if err := i.rt.Pull(ctx, i.image); err != nil {
		return fmt.Errorf("pull %s: %w", i.image, err)
	}
	if i.verifier == nil {
		i.log.Info("runner image pulled", "image", i.image)
		return nil
	}
	digests, err := i.rt.Digests(ctx, i.image, i.repo)
	if err != nil {
		return fmt.Errorf("digest of %s: %w", i.image, err)
	}
	if _, last := i.verified(); slices.Contains(digests, last) {
		i.log.Info("runner image unchanged", "image", i.image, "digest", last)
		return nil
	}
	// The attestation may be about the digest pulled, or, for a multi-platform image, about its index.
	var ref, digest string
	var res attest.Result
	var errs []error
	for _, d := range digests {
		r, err := i.verifier.Verify(ctx, i.repo+"@"+d)
		if err == nil {
			ref, digest, res = i.repo+"@"+d, d, r
			break
		}
		errs = append(errs, err)
	}
	if ref == "" {
		return fmt.Errorf("verify the build provenance of %s (pulled as %s): %w", i.repo+"@"+digests[0], i.image, errors.Join(errs...))
	}
	if err := i.rt.Tag(ctx, ref, i.repo+":"+VerifiedTag); err != nil {
		return fmt.Errorf("tag the verified %s: %w", ref, err)
	}
	i.mu.Lock()
	i.current, i.digest = ref, digest
	i.mu.Unlock()
	i.log.Info("runner image verified", "image", i.image, "digest", digest, "runner_image", ref,
		"signer_workflow", res.SignerWorkflow, "source_ref", res.SourceRef, "source_digest", res.SourceDigest, "run", res.RunID)
	return nil
}

// logFailure logs an error of refresh. Without runner.verify it is a warning: the image pulled before stays in use as
// before. With runner.verify it is an error, as runners keep an older image, or none start.
func (i *runnerImage) logFailure(err error) {
	if i.verifier == nil {
		i.log.Warn("refresh runner image", "image", i.image, "error", err)
		return
	}
	current, digest := i.verified()
	if current == "" {
		i.log.Error("no verified runner image; runners do not start, and jobs wait in the queue, until one is verified",
			"image", i.image, "error", err)
		return
	}
	i.log.Error("runner image not verified; runners keep starting from the image verified before",
		"image", i.image, "runner_image", current, "digest", digest, "error", err)
}

// next returns how long to wait before the next refresh: refreshEvery (runner.image_refresh_hours, which is at least an
// hour: the configuration takes 0 for the default, 24), or, while no image is verified, imageRetryMin doubled at each
// retry up to imageRetryMax.
func (i *runnerImage) next(refreshEvery time.Duration) time.Duration {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.current != "" {
		i.retries = 0
		return refreshEvery
	}
	d := imageRetryMax
	if i.retries < 10 {
		d = min(imageRetryMin<<i.retries, imageRetryMax)
	}
	i.retries++
	return d
}
