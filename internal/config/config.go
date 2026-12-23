// Package config loads settings for all three ForgeOps binaries.
//
// Precedence (highest wins): real environment variables > .env file > defaults below.
// Every key maps to an env var by upper-casing it and replacing "." with "_",
// e.g. "database.max_open_conns" <- DATABASE_MAX_OPEN_CONNS.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/spf13/viper"
)

type Config struct {
	App          AppConfig
	ControlPlane ControlPlaneConfig
	Executor     ExecutorConfig
	Router       RouterConfig
	Database     DatabaseConfig
	Redis        RedisConfig
	Secrets      SecretsConfig
}

type SecretsConfig struct {
	// Keys encrypts env vars at rest: "version:base64key" pairs (see secrets.ParseKeyring).
	// Secret, never defaulted. Only the controlplane reads it, and it refuses to boot
	// without one rather than failing on the first request.
	Keys string
}

type AppConfig struct {
	Env             string        // "development" or "production"
	ShutdownTimeout time.Duration // how long in-flight requests get to finish on SIGTERM
}

type ControlPlaneConfig struct {
	Addr string // API listener; also serves /healthz and /readyz
}

type ExecutorConfig struct {
	OpsAddr string // the executor has no public API, only health (and /metrics in Phase 10)
	// WorkspaceDir holds one directory per build while it is cloned. The executor owns
	// it: everything in it is deleted at boot. Each executor needs its own.
	WorkspaceDir string
	PollInterval time.Duration // fallback: how long to wait for the Redis doorbell before claiming anyway

	// The registry builds push to, as build daemons reach it on the build network.
	Registry         string
	RegistryUser     string
	RegistryPassword string // secret, never defaulted; only the executor needs it
	RegistryInsecure bool   // plain HTTP; refused in production
	// Per-build sandbox: the network build daemons join, the daemon image, and the
	// limits one build (daemon and steps together) gets.
	BuildNetwork     string
	BuildDaemonImage string
	BuildTimeout     time.Duration
	BuildMemoryMB    int64
	BuildCPUs        float64
	BuildDiskMB      int64 // what one build may write; measured, see builder.watchDisk
}

type RouterConfig struct {
	Addr    string // public proxy listener — every path here belongs to tenant apps
	OpsAddr string // health lives on a separate port so it never shadows a tenant's /healthz
}

type DatabaseConfig struct {
	DSN             string // secret: comes from DATABASE_DSN, never defaulted
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

type RedisConfig struct {
	Addr     string
	Password string
	DB       int
}

// Load reads configuration. It does not validate connection strings — each
// connector (database.NewPostgres, ...) rejects the empty values it needs,
// because the router legitimately runs without Postgres.
func Load() (*Config, error) {
	// Missing .env is fine (containers inject real env vars instead).
	// godotenv never overwrites a variable that is already set.
	if err := godotenv.Load(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading .env: %w", err)
	}

	// A private instance instead of the viper global: three binaries share this
	// package, and tests can call Load() repeatedly without leaking state.
	v := viper.New()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	v.SetDefault("app.env", "development")
	v.SetDefault("app.shutdown_timeout", "15s")
	v.SetDefault("controlplane.addr", ":8080")
	v.SetDefault("executor.ops_addr", ":8081")
	v.SetDefault("executor.workspace_dir", filepath.Join(os.TempDir(), "forgeops-workspaces"))
	v.SetDefault("executor.poll_interval", "30s")
	v.SetDefault("executor.registry", "registry:5000")
	v.SetDefault("executor.registry_user", "forgeops")
	v.SetDefault("executor.registry_insecure", false)
	v.SetDefault("executor.build_network", "forgeops-build")
	v.SetDefault("executor.build_daemon_image", "moby/buildkit:v0.35.2-rootless")
	v.SetDefault("executor.build_timeout", "15m")
	v.SetDefault("executor.build_memory_mb", 2048)
	v.SetDefault("executor.build_cpus", 2)
	v.SetDefault("executor.build_disk_mb", 10240)
	v.SetDefault("router.addr", ":8000")
	v.SetDefault("router.ops_addr", ":8082")
	v.SetDefault("database.max_open_conns", 25)
	v.SetDefault("database.max_idle_conns", 10)
	v.SetDefault("database.conn_max_lifetime", "5m")
	v.SetDefault("redis.addr", "localhost:6380")
	v.SetDefault("redis.db", 0)

	cfg := &Config{
		App: AppConfig{
			Env:             v.GetString("app.env"),
			ShutdownTimeout: v.GetDuration("app.shutdown_timeout"),
		},
		ControlPlane: ControlPlaneConfig{
			Addr: v.GetString("controlplane.addr"),
		},
		Executor: ExecutorConfig{
			OpsAddr:      v.GetString("executor.ops_addr"),
			WorkspaceDir: v.GetString("executor.workspace_dir"),
			PollInterval: v.GetDuration("executor.poll_interval"),

			Registry:         v.GetString("executor.registry"),
			RegistryUser:     v.GetString("executor.registry_user"),
			RegistryPassword: v.GetString("executor.registry_password"),
			RegistryInsecure: v.GetBool("executor.registry_insecure"),
			BuildNetwork:     v.GetString("executor.build_network"),
			BuildDaemonImage: v.GetString("executor.build_daemon_image"),
			BuildTimeout:     v.GetDuration("executor.build_timeout"),
			BuildMemoryMB:    v.GetInt64("executor.build_memory_mb"),
			BuildCPUs:        v.GetFloat64("executor.build_cpus"),
			BuildDiskMB:      v.GetInt64("executor.build_disk_mb"),
		},
		Router: RouterConfig{
			Addr:    v.GetString("router.addr"),
			OpsAddr: v.GetString("router.ops_addr"),
		},
		Database: DatabaseConfig{
			DSN:             v.GetString("database.dsn"),
			MaxOpenConns:    v.GetInt("database.max_open_conns"),
			MaxIdleConns:    v.GetInt("database.max_idle_conns"),
			ConnMaxLifetime: v.GetDuration("database.conn_max_lifetime"),
		},
		Redis: RedisConfig{
			Addr:     v.GetString("redis.addr"),
			Password: v.GetString("redis.password"),
			DB:       v.GetInt("redis.db"),
		},
		Secrets: SecretsConfig{
			Keys: v.GetString("secrets.keys"),
		},
	}

	if cfg.App.Env != "development" && cfg.App.Env != "production" {
		return nil, fmt.Errorf("APP_ENV must be development or production, got %q", cfg.App.Env)
	}
	if cfg.App.ShutdownTimeout <= 0 {
		return nil, fmt.Errorf("APP_SHUTDOWN_TIMEOUT must be positive, got %s", cfg.App.ShutdownTimeout)
	}
	if cfg.Executor.PollInterval < 100*time.Millisecond {
		return nil, fmt.Errorf("EXECUTOR_POLL_INTERVAL must be at least 100ms, got %s", cfg.Executor.PollInterval)
	}
	// Relative would depend on the directory the executor happens to start in, and the
	// executor deletes everything inside this directory at boot.
	if !filepath.IsAbs(cfg.Executor.WorkspaceDir) {
		return nil, fmt.Errorf("EXECUTOR_WORKSPACE_DIR must be an absolute path, got %q", cfg.Executor.WorkspaceDir)
	}
	if err := cfg.Executor.checkBuild(); err != nil {
		return nil, err
	}
	if err := cfg.Database.check(); err != nil {
		return nil, err
	}
	if cfg.IsProduction() {
		if err := cfg.checkProduction(); err != nil {
			return nil, err
		}
	}

	return cfg, nil
}

// check rejects pool settings database/sql would accept but misread: 0 open
// connections means "unlimited", not "none", and a negative lifetime means "forever".
func (d DatabaseConfig) check() error {
	if d.MaxOpenConns < 1 {
		return fmt.Errorf("DATABASE_MAX_OPEN_CONNS must be at least 1, got %d", d.MaxOpenConns)
	}
	if d.MaxIdleConns < 0 || d.MaxIdleConns > d.MaxOpenConns {
		return fmt.Errorf("DATABASE_MAX_IDLE_CONNS must be between 0 and DATABASE_MAX_OPEN_CONNS (%d), got %d", d.MaxOpenConns, d.MaxIdleConns)
	}
	if d.ConnMaxLifetime < 0 {
		return fmt.Errorf("DATABASE_CONN_MAX_LIFETIME must not be negative, got %s", d.ConnMaxLifetime)
	}
	return nil
}

// checkBuild range-checks the build limits. A build with no memory or time limit is
// exactly what the limits exist to stop, so zero is refused, not read as "none".
func (e ExecutorConfig) checkBuild() error {
	if e.BuildTimeout < time.Minute || e.BuildTimeout > 2*time.Hour {
		return fmt.Errorf("EXECUTOR_BUILD_TIMEOUT must be between 1m and 2h, got %s", e.BuildTimeout)
	}
	if e.BuildMemoryMB < 256 || e.BuildMemoryMB > 64<<10 {
		return fmt.Errorf("EXECUTOR_BUILD_MEMORY_MB must be between 256 and 65536, got %d", e.BuildMemoryMB)
	}
	if e.BuildCPUs < 0.5 || e.BuildCPUs > 64 {
		return fmt.Errorf("EXECUTOR_BUILD_CPUS must be between 0.5 and 64, got %g", e.BuildCPUs)
	}
	if e.BuildDiskMB < 1024 || e.BuildDiskMB > 1<<20 {
		return fmt.Errorf("EXECUTOR_BUILD_DISK_MB must be between 1024 and 1048576, got %d", e.BuildDiskMB)
	}
	if e.Registry == "" || e.BuildNetwork == "" || e.BuildDaemonImage == "" {
		return errors.New("EXECUTOR_REGISTRY, EXECUTOR_BUILD_NETWORK and EXECUTOR_BUILD_DAEMON_IMAGE must not be empty")
	}
	// Rootless BuildKit runs every build step on its daemon's network. "host" would put
	// tenant code on the machine's own network, next to every local service (Phase 4
	// audit, L3); "none" would break every build.
	if strings.EqualFold(e.BuildNetwork, "host") || strings.EqualFold(e.BuildNetwork, "none") {
		return fmt.Errorf("EXECUTOR_BUILD_NETWORK must be a network of its own, not %q", e.BuildNetwork)
	}
	return nil
}

// checkProduction refuses the local-dev shortcuts that must never reach a real
// deployment: Postgres without TLS, Redis without a password, and a registry over
// plain HTTP. (Errors name the setting, never its value: the DSN holds a password.)
func (c *Config) checkProduction() error {
	if strings.Contains(strings.ToLower(c.Database.DSN), "sslmode=disable") {
		return errors.New("APP_ENV=production: DATABASE_DSN must not use sslmode=disable; use sslmode=verify-full")
	}
	if c.Redis.Password == "" {
		return errors.New("APP_ENV=production: REDIS_PASSWORD is required")
	}
	if c.Executor.RegistryInsecure {
		return errors.New("APP_ENV=production: EXECUTOR_REGISTRY_INSECURE must be false; serve the registry over TLS")
	}
	return nil
}

func (c *Config) IsProduction() bool {
	return c.App.Env == "production"
}
