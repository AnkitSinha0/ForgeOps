// Package worker is the executor's build loop. Phase 3 takes a queued build as far as
// a clean checkout of its exact commit and a detected framework, then stops: building
// an image is Phase 4.
package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/models"
	"github.com/AnkitSinha0/forgeops/internal/repositories"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Cloner is the part of git.Cloner the worker uses, so tests can clone locally.
type Cloner interface {
	Clone(ctx context.Context, repoURL, branch, sha, workspace string) (string, error)
}

var _ Cloner = (*git.Cloner)(nil)

type Worker struct {
	builds    repositories.BuildRepository
	projects  repositories.ProjectRepository
	cloner    Cloner
	workspace string
	interval  time.Duration
	log       *zap.Logger
}

func New(builds repositories.BuildRepository, projects repositories.ProjectRepository, cloner Cloner,
	workspace string, interval time.Duration, log *zap.Logger) *Worker {
	return &Worker{builds: builds, projects: projects, cloner: cloner, workspace: workspace, interval: interval, log: log}
}

// Run cleans the workspace, then takes queued builds one at a time until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.sweep(); err != nil {
		return err
	}
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		// Drain the queue before waiting again, so a burst of pushes doesn't wait one
		// interval per build.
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
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// sweep removes workspaces left by an executor that crashed mid-clone. Only entries
// named like a build ID are touched, so a mistyped EXECUTOR_WORKSPACE_DIR pointing at
// a real directory loses nothing.
func (w *Worker) sweep() error {
	if err := os.MkdirAll(w.workspace, 0o700); err != nil {
		return fmt.Errorf("creating workspace dir: %w", err)
	}
	entries, err := os.ReadDir(w.workspace)
	if err != nil {
		return fmt.Errorf("reading workspace dir: %w", err)
	}
	for _, e := range entries {
		if id, err := uuid.Parse(e.Name()); err != nil || id.String() != e.Name() {
			continue
		}
		if err := os.RemoveAll(filepath.Join(w.workspace, e.Name())); err != nil {
			return fmt.Errorf("removing stale workspace %s: %w", e.Name(), err)
		}
		w.log.Info("removed stale workspace", zap.String("build_id", e.Name()))
	}
	return nil
}

// RunOne claims one queued build and takes it as far as Phase 3 goes. It reports
// whether there was a build to claim. Errors returned are the platform's own
// (the database is down); a repository's problems end up on the build row instead.
func (w *Worker) RunOne(ctx context.Context) (bool, error) {
	b, err := w.builds.ClaimNextQueued(ctx)
	if errors.Is(err, repositories.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	log := w.log.With(zap.String("build_id", b.ID.String()), zap.String("tenant_id", b.TenantID.String()))
	reason := w.process(ctx, b, log)
	// The reason is recorded with a context of its own: if ctx was cancelled by a
	// shutdown, the build must still leave "building", or it would sit there forever.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := w.builds.MarkFailed(recordCtx, b.TenantID, b.ID, reason); err != nil {
		return true, fmt.Errorf("recording build %s: %w", b.ID, err)
	}
	return true, nil
}

// process returns the text stored on the build. In Phase 3 every build ends as failed,
// because nothing builds an image yet; on success the reason says what was found.
func (w *Worker) process(ctx context.Context, b *models.Build, log *zap.Logger) string {
	p, err := w.projects.FindByID(ctx, b.TenantID, b.ProjectID)
	if err != nil {
		log.Error("loading project", zap.Error(err))
		return "internal error: the project could not be loaded"
	}

	dir := filepath.Join(w.workspace, b.ID.String())
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Error("removing workspace", zap.Error(err))
		}
	}()

	start := time.Now()
	src, err := w.cloner.Clone(ctx, p.RepoURL, b.Branch, b.CommitSHA, dir)
	if err != nil {
		log.Warn("clone failed", zap.Error(err))
		return cloneFailure(ctx, err)
	}
	strategy, err := git.Detect(src)
	if err != nil {
		log.Warn("detect failed", zap.Error(err))
		if errors.Is(err, git.ErrNoFramework) {
			return err.Error()
		}
		return "could not read the project files: " + err.Error()
	}
	log.Info("cloned and detected", zap.String("commit", b.CommitSHA),
		zap.String("strategy", strategy.String()), zap.Duration("took", time.Since(start)))
	return fmt.Sprintf("cloned %s and detected %s; image builds arrive in Phase 4", b.CommitSHA[:12], strategy)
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
