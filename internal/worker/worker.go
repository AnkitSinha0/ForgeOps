// Package worker is the executor's build loop: wait for the doorbell, claim a build
// from Postgres, hold its lease with a heartbeat while it is cloned and built, and
// record the result on the attempt it claimed.
package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/builder"
	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/models"
	"github.com/AnkitSinha0/forgeops/internal/repositories"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// Cloner is the part of git.Cloner the worker uses, so tests can clone locally.
type Cloner interface {
	Clone(ctx context.Context, repoURL, branch, sha, workspace string) (string, error)
}

var _ Cloner = (*git.Cloner)(nil)

// ImageBuilder is the part of builder.Builder the worker uses.
type ImageBuilder interface {
	Build(ctx context.Context, job builder.Job) (imageRef string, err error)
	Sweep(ctx context.Context, live builder.LiveFunc) error
}

var _ ImageBuilder = (*builder.Builder)(nil)

// Bell is the doorbell (queue.Doorbell): Ring after handing a build back to the
// queue, Wait for a new one. It carries no data, so losing a ring only delays a build
// until the fallback poll.
type Bell interface {
	Ring(ctx context.Context) error
	Wait(ctx context.Context, timeout time.Duration) (bool, error)
}

// Options are the worker's timings. Zero values take the defaults below.
type Options struct {
	// Workspace holds one directory per build. The worker owns it: build directories
	// left in it are deleted at start.
	Workspace string
	// FallbackPoll is how long the worker waits for the doorbell before claiming
	// anyway. It bounds how late a build starts if a ring is lost.
	FallbackPoll time.Duration
	// HeartbeatEvery is how often the lease is renewed while a build runs.
	HeartbeatEvery time.Duration
	// StaleAfter is how old a heartbeat must be before the reaper decides the
	// executor holding it is dead. It must cover several heartbeats plus clock skew
	// between executors: the heartbeat is written with one executor's clock and
	// judged with another's.
	StaleAfter time.Duration
	// MaxAttempts is how many times a build may be claimed. A build that loses its
	// executor this many times fails instead of going back to the queue, so a build
	// that kills its executor every time can't do it forever.
	MaxAttempts int
}

const (
	defaultFallbackPoll   = 30 * time.Second
	defaultHeartbeatEvery = 10 * time.Second
	defaultStaleAfter     = 60 * time.Second
	defaultMaxAttempts    = 2
)

func (o Options) withDefaults() Options {
	if o.FallbackPoll <= 0 {
		o.FallbackPoll = defaultFallbackPoll
	}
	if o.HeartbeatEvery <= 0 {
		o.HeartbeatEvery = defaultHeartbeatEvery
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = defaultStaleAfter
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = defaultMaxAttempts
	}
	return o
}

// Reasons recorded when a build loses its executor. Both are the platform's fault,
// not the tenant's, and say so.
const (
	reasonExecutorLost     = "the executor running this build stopped responding, on every attempt; push again to retry"
	reasonExecutorShutdown = "the executor shut down during this build, on every attempt; push again to retry"
)

type Worker struct {
	builds   repositories.BuildRepository
	projects repositories.ProjectRepository
	cloner   Cloner
	images   ImageBuilder
	bell     Bell
	opt      Options
	log      *zap.Logger
}

func New(builds repositories.BuildRepository, projects repositories.ProjectRepository, cloner Cloner,
	images ImageBuilder, bell Bell, opt Options, log *zap.Logger) *Worker {
	return &Worker{builds: builds, projects: projects, cloner: cloner, images: images, bell: bell,
		opt: opt.withDefaults(), log: log}
}

// Run cleans the workspace, then runs builds until ctx ends. The reaper runs beside
// the build loop, so a build whose executor died is handed back even while this
// executor is busy with a long build of its own.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.sweep(); err != nil {
		return err
	}
	w.sweepDaemons(ctx)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { w.reapLoop(gctx); return nil })
	g.Go(func() error { w.buildLoop(gctx); return nil })
	return g.Wait()
}

func (w *Worker) buildLoop(ctx context.Context) {
	for {
		// Drain before waiting again: one ring may stand for many queued builds.
		for ctx.Err() == nil {
			did, err := w.RunOne(ctx)
			if err != nil {
				w.log.Error("build step failed", zap.Error(err))
				break
			}
			if !did {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
		if _, err := w.bell.Wait(ctx, w.opt.FallbackPoll); err != nil {
			// Redis is down: fall back to polling Postgres at the fallback interval.
			w.log.Warn("waiting for the doorbell failed; polling instead", zap.Error(err))
			if !sleep(ctx, w.opt.FallbackPoll) {
				return
			}
		}
	}
}

// reapLoop hands back dead executors' builds, then removes build daemons whose
// attempt is over (a dead executor's daemon outlives it; once its build has been
// handed back, the sweep sees the attempt is no longer live).
func (w *Worker) reapLoop(ctx context.Context) {
	for sleep(ctx, w.opt.StaleAfter/2) {
		w.ReapOnce(ctx)
		w.sweepDaemons(ctx)
	}
}

func (w *Worker) sweepDaemons(ctx context.Context) {
	if err := w.images.Sweep(ctx, w.builds.AttemptLive); err != nil && ctx.Err() == nil {
		w.log.Error("sweeping build daemons", zap.Error(err))
	}
}

// ReapOnce hands back every build whose executor stopped heartbeating.
func (w *Worker) ReapOnce(ctx context.Context) {
	cutoff := time.Now().Add(-w.opt.StaleAfter)
	requeued, failed, err := w.builds.RequeueStale(ctx, cutoff, w.opt.MaxAttempts, reasonExecutorLost)
	if err != nil {
		w.log.Error("reaping stale builds", zap.Error(err))
		return
	}
	if requeued+failed > 0 {
		w.log.Warn("reaped builds whose executor stopped", zap.Int("requeued", requeued), zap.Int("failed", failed))
	}
	if requeued > 0 {
		w.ring(ctx)
	}
}

func (w *Worker) ring(ctx context.Context) {
	if err := w.bell.Ring(ctx); err != nil {
		w.log.Warn("ringing the doorbell failed; the fallback poll will pick the build up", zap.Error(err))
	}
}

// sleep waits for d or ctx, and reports whether ctx is still live.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// sweep removes workspaces left by an executor that crashed mid-build. Only entries
// named like a build ID are touched, so a mistyped EXECUTOR_WORKSPACE_DIR pointing at
// a real directory loses nothing.
func (w *Worker) sweep() error {
	if err := os.MkdirAll(w.opt.Workspace, 0o700); err != nil {
		return fmt.Errorf("creating workspace dir: %w", err)
	}
	entries, err := os.ReadDir(w.opt.Workspace)
	if err != nil {
		return fmt.Errorf("reading workspace dir: %w", err)
	}
	for _, e := range entries {
		if id, err := uuid.Parse(e.Name()); err != nil || id.String() != e.Name() {
			continue
		}
		if err := os.RemoveAll(filepath.Join(w.opt.Workspace, e.Name())); err != nil {
			return fmt.Errorf("removing stale workspace %s: %w", e.Name(), err)
		}
		w.log.Info("removed stale workspace", zap.String("build_id", e.Name()))
	}
	return nil
}

// outcome is what a build attempt produced: an image, or the reason it failed.
type outcome struct {
	imageRef string
	reason   string
}

// RunOne claims one build and runs it under a lease. It reports whether there was a
// build to claim. Errors returned are the platform's own (the database is down); a
// repository's problems end up on the build row instead.
func (w *Worker) RunOne(ctx context.Context) (bool, error) {
	b, err := w.builds.ClaimNextQueued(ctx)
	if errors.Is(err, repositories.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	log := w.log.With(zap.String("build_id", b.ID.String()), zap.String("tenant_id", b.TenantID.String()),
		zap.Int("attempt", b.Attempts))

	buildCtx, cancelBuild := context.WithCancel(ctx)
	defer cancelBuild()
	lost := w.holdLease(buildCtx, cancelBuild, b, log)
	out := w.process(buildCtx, b, log)
	cancelBuild()
	leaseLost := lost()

	// The result is recorded with a context of its own: if ctx was cancelled by a
	// shutdown, the build must still leave "building", or it would sit there until
	// the reaper notices.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	switch {
	case leaseLost:
		// Another attempt owns the build now; anything written here would be refused.
		log.Warn("lost the lease; the result of this attempt is discarded")
		return true, nil
	case ctx.Err() != nil:
		requeued, err := w.builds.ReleaseAttempt(recordCtx, b.TenantID, b.ID, b.Attempts, w.opt.MaxAttempts, reasonExecutorShutdown)
		if err != nil {
			return true, w.recordErr(b, err, log)
		}
		if requeued {
			w.ring(recordCtx)
		}
		log.Info("handed the build back on shutdown", zap.Bool("requeued", requeued))
		return true, nil
	case out.imageRef != "":
		err = w.builds.SucceedAttempt(recordCtx, b.TenantID, b.ID, b.Attempts, out.imageRef)
	default:
		err = w.builds.FailAttempt(recordCtx, b.TenantID, b.ID, b.Attempts, out.reason)
	}
	if err != nil {
		return true, w.recordErr(b, err, log)
	}
	return true, nil
}

// recordErr: a lost lease at the last moment is not the platform's error.
func (w *Worker) recordErr(b *models.Build, err error, log *zap.Logger) error {
	if errors.Is(err, repositories.ErrInvalidTransition) {
		log.Warn("lost the lease before the result was recorded; it is discarded")
		return nil
	}
	return fmt.Errorf("recording build %s: %w", b.ID, err)
}

// holdLease renews the lease every HeartbeatEvery until ctx ends. If the lease is
// gone (the reaper handed the build back because heartbeats stopped arriving), it
// cancels the build. The returned function waits for the heartbeat goroutine to stop
// and reports whether the lease was lost.
func (w *Worker) holdLease(ctx context.Context, cancelBuild context.CancelFunc, b *models.Build, log *zap.Logger) func() bool {
	var (
		wg   sync.WaitGroup
		lost bool
	)
	wg.Go(func() {
		for sleep(ctx, w.opt.HeartbeatEvery) {
			err := w.builds.Heartbeat(ctx, b.TenantID, b.ID, b.Attempts)
			switch {
			case err == nil:
			case errors.Is(err, repositories.ErrInvalidTransition), errors.Is(err, repositories.ErrNotFound):
				lost = true
				cancelBuild()
				return
			case ctx.Err() != nil:
				return
			default:
				// A database blip: keep building and try again next beat. If the blip
				// outlasts StaleAfter, the reaper hands the build back and the next
				// beat finds the lease gone.
				log.Warn("heartbeat failed", zap.Error(err))
			}
		}
	})
	return func() bool { wg.Wait(); return lost }
}

// process clones, detects and builds. It returns the image, or a reason the tenant
// can read.
func (w *Worker) process(ctx context.Context, b *models.Build, log *zap.Logger) outcome {
	p, err := w.projects.FindByID(ctx, b.TenantID, b.ProjectID)
	if err != nil {
		log.Error("loading project", zap.Error(err))
		return outcome{reason: "internal error: the project could not be loaded"}
	}

	dir := filepath.Join(w.opt.Workspace, b.ID.String())
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Error("removing workspace", zap.Error(err))
		}
	}()

	start := time.Now()
	src, err := w.cloner.Clone(ctx, p.RepoURL, b.Branch, b.CommitSHA, dir)
	if err != nil {
		log.Warn("clone failed", zap.Error(err))
		return outcome{reason: cloneFailure(ctx, err)}
	}
	strategy, err := git.Detect(src)
	if err != nil {
		log.Warn("detect failed", zap.Error(err))
		if errors.Is(err, git.ErrNoFramework) {
			return outcome{reason: err.Error()}
		}
		return outcome{reason: "could not read the project files: " + err.Error()}
	}
	log.Info("cloned and detected", zap.String("commit", b.CommitSHA),
		zap.String("strategy", strategy.String()), zap.Duration("took", time.Since(start)))

	start = time.Now()
	ref, err := w.images.Build(ctx, builder.Job{
		BuildID: b.ID, TenantID: b.TenantID, ProjectID: b.ProjectID, Attempt: b.Attempts,
		Src: src, Work: dir, Strategy: strategy,
	})
	if err != nil {
		log.Warn("image build failed", zap.Error(err), zap.Duration("took", time.Since(start)))
		return outcome{reason: buildFailure(ctx, err)}
	}
	log.Info("image built", zap.String("image", ref), zap.Duration("took", time.Since(start)))
	return outcome{imageRef: ref}
}

// buildFailure is what the tenant sees when the image build fails. The tenant's own
// build output is theirs to see; the platform's errors (Docker, the registry) are not.
func buildFailure(ctx context.Context, err error) string {
	var be *builder.BuildError
	switch {
	case errors.As(err, &be):
		return be.Error()
	case errors.Is(err, builder.ErrTimeout), errors.Is(err, builder.ErrOutOfMemory), errors.Is(err, builder.ErrDiskLimit),
		errors.Is(err, builder.ErrUnsupported):
		return err.Error()
	case ctx.Err() != nil:
		return "the executor shut down during the build; push again to retry"
	}
	return "internal error: the build could not run"
}

// cloneFailure is what the tenant sees. Known failures are explained; anything else
// stays generic, because a raw error could describe the executor's network or disk.
func cloneFailure(ctx context.Context, err error) string {
	for _, known := range []error{git.ErrBranchMoved, git.ErrUnreachable, git.ErrUnsafeRepo,
		git.ErrForbiddenAddress, git.ErrTooLarge, git.ErrBadInput} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "the clone took longer than its time limit"
	case ctx.Err() != nil:
		return "the executor shut down during the clone; push again to retry"
	}
	return "the clone failed"
}
