// Command executor is the ForgeOps build worker. It waits on the Redis doorbell, claims
// queued builds from Postgres under a lease, clones each one's exact commit into a
// private workspace, detects the framework, and builds and pushes the image in a
// BuildKit daemon of its own (internal/builder).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/AnkitSinha0/forgeops/internal/builder"
	"github.com/AnkitSinha0/forgeops/internal/config"
	"github.com/AnkitSinha0/forgeops/internal/database"
	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/AnkitSinha0/forgeops/internal/health"
	"github.com/AnkitSinha0/forgeops/internal/httpserver"
	"github.com/AnkitSinha0/forgeops/internal/queue"
	"github.com/AnkitSinha0/forgeops/internal/repositories"
	"github.com/AnkitSinha0/forgeops/internal/worker"
	"github.com/AnkitSinha0/forgeops/pkg/logger"
	"github.com/moby/moby/client"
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

	// The registry password is the one secret the executor needs; refuse to start
	// without it rather than fail every build.
	if cfg.Executor.RegistryPassword == "" {
		return errors.New("EXECUTOR_REGISTRY_PASSWORD is required")
	}
	docker, err := client.New(client.FromEnv)
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	defer func() { _ = docker.Close() }()
	images := builder.New(docker, builder.Config{
		DaemonImage:      cfg.Executor.BuildDaemonImage,
		Network:          cfg.Executor.BuildNetwork,
		Registry:         cfg.Executor.Registry,
		RegistryUser:     cfg.Executor.RegistryUser,
		RegistryPassword: cfg.Executor.RegistryPassword,
		RegistryInsecure: cfg.Executor.RegistryInsecure,
		MemoryBytes:      cfg.Executor.BuildMemoryMB << 20,
		DiskBytes:        cfg.Executor.BuildDiskMB << 20,
		NanoCPUs:         int64(cfg.Executor.BuildCPUs * 1e9),
		Timeout:          cfg.Executor.BuildTimeout,
	}, log)
	if err := images.Prepare(ctx); err != nil {
		return err
	}

	w := worker.New(
		repositories.NewBuildRepository(db),
		repositories.NewProjectRepository(db),
		git.NewCloner(git.DefaultLimits),
		images,
		queue.NewDoorbell(rdb),
		worker.Options{Workspace: cfg.Executor.WorkspaceDir, FallbackPoll: cfg.Executor.PollInterval},
		log,
	)
	log.Info("executor started", zap.String("workspace", cfg.Executor.WorkspaceDir))

	srv := httpserver.New(cfg.Executor.OpsAddr, hh.OpsMux())
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return w.Run(gctx) })
	g.Go(func() error { return httpserver.Serve(gctx, "ops", srv, cfg.App.ShutdownTimeout, log) })
	return g.Wait()
}
