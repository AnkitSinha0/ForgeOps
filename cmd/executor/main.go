// Command executor is the ForgeOps build worker. Phase 3: it picks up queued builds,
// clones each one's exact commit into a private workspace and detects the framework.
// Building an image from it is Phase 4, and the Redis queue replaces polling there.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/AnkitSinha0/forgeops/internal/config"
	"github.com/AnkitSinha0/forgeops/internal/database"
	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/health"
	"github.com/AnkitSinha0/forgeops/internal/httpserver"
	"github.com/AnkitSinha0/forgeops/internal/repositories"
	"github.com/AnkitSinha0/forgeops/internal/worker"
	"github.com/AnkitSinha0/forgeops/pkg/logger"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

const serviceName = "executor"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", serviceName, err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	log, err := logger.New(cfg.App.Env, serviceName)
	if err != nil {
		return fmt.Errorf("building logger: %w", err)
	}
	defer func() { _ = log.Sync() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Postgres: build records. Redis: the build queue (Phase 4).
	db, err := database.NewPostgres(ctx, cfg.Database, cfg.App.Env, log)
	if err != nil {
		return err
	}
	defer func() { _ = database.ClosePostgres(db) }()

	rdb, err := database.NewRedis(ctx, cfg.Redis, log)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	hh := health.NewHandler(serviceName, log,
		health.Check{Name: "postgres", Ping: database.PingPostgres(db)},
		health.Check{Name: "redis", Ping: database.PingRedis(rdb)},
	)

	w := worker.New(
		repositories.NewBuildRepository(db),
		repositories.NewProjectRepository(db),
		git.NewCloner(git.DefaultLimits),
		cfg.Executor.WorkspaceDir, cfg.Executor.PollInterval, log,
	)
	log.Info("executor started", zap.String("workspace", cfg.Executor.WorkspaceDir))

	srv := httpserver.New(cfg.Executor.OpsAddr, hh.OpsMux())
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return w.Run(gctx) })
	g.Go(func() error { return httpserver.Serve(gctx, "ops", srv, cfg.App.ShutdownTimeout, log) })
	return g.Wait()
}
