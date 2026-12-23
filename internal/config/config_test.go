package config

import (
	"strings"
	"testing"
)

// Security audit 2026-11-11, finding L10. Red against f85ea24: every case loaded.
// (t.Setenv rules out t.Parallel here.)

func TestPoolSettingsAreRangeChecked(t *testing.T) {
	for _, c := range []struct{ name, key, value string }{
		{"zero open conns means unlimited in database/sql", "DATABASE_MAX_OPEN_CONNS", "0"},
		{"negative open conns", "DATABASE_MAX_OPEN_CONNS", "-1"},
		{"more idle than open", "DATABASE_MAX_IDLE_CONNS", "100"},
		{"negative idle", "DATABASE_MAX_IDLE_CONNS", "-1"},
		{"negative lifetime", "DATABASE_CONN_MAX_LIFETIME", "-5m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(c.key, c.value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s loaded", c.key, c.value)
			}
		})
	}
	if _, err := Load(); err != nil {
		t.Fatalf("defaults refused: %v", err)
	}
}

// The dev defaults (no TLS to Postgres, no Redis password) must not reach production
// by accident.
func TestProductionRefusesDevDefaults(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("REDIS_PASSWORD", "s3cret")
	t.Setenv("DATABASE_DSN", "postgres://u:p@db:5432/forgeops?sslmode=disable")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "sslmode") {
		t.Fatalf("sslmode=disable in production: err = %v", err)
	}

	t.Setenv("DATABASE_DSN", "postgres://u:p@db:5432/forgeops?sslmode=verify-full")
	t.Setenv("REDIS_PASSWORD", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "REDIS_PASSWORD") {
		t.Fatalf("empty REDIS_PASSWORD in production: err = %v", err)
	}

	t.Setenv("REDIS_PASSWORD", "s3cret")
	t.Setenv("EXECUTOR_REGISTRY_INSECURE", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "EXECUTOR_REGISTRY_INSECURE") {
		t.Fatalf("plain-HTTP registry in production: err = %v", err)
	}

	t.Setenv("EXECUTOR_REGISTRY_INSECURE", "false")
	if _, err := Load(); err != nil {
		t.Fatalf("a proper production config was refused: %v", err)
	}
}

// A build without a real memory or time limit is what the limits exist to stop.
func TestBuildLimitsAreRangeChecked(t *testing.T) {
	for _, c := range []struct{ key, value string }{
		{"EXECUTOR_BUILD_TIMEOUT", "0s"},
		{"EXECUTOR_BUILD_TIMEOUT", "3h"},
		{"EXECUTOR_BUILD_MEMORY_MB", "0"},
		{"EXECUTOR_BUILD_MEMORY_MB", "100"},
		{"EXECUTOR_BUILD_CPUS", "0"},
		// (An empty EXECUTOR_BUILD_NETWORK can't be tested here: viper treats an empty
		// variable as unset and uses the default, which is the safe outcome anyway.)
	} {
		t.Run(c.key+"="+c.value, func(t *testing.T) {
			t.Setenv(c.key, c.value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "EXECUTOR_") {
				t.Fatalf("%s=%q loaded: err = %v", c.key, c.value, err)
			}
		})
	}
	if _, err := Load(); err != nil {
		t.Fatalf("the defaults were refused: %v", err)
	}
}

// L3 (Phase 4 audit): rootless BuildKit runs every build step on its daemon's network.
// "host" would put tenant steps on the machine's own network, next to every local
// service; "none" would break every build. Both are refused.
func TestBuildNetworkCannotBeHostOrNone(t *testing.T) {
	for _, n := range []string{"host", "HOST", "none"} {
		t.Run(n, func(t *testing.T) {
			t.Setenv("EXECUTOR_BUILD_NETWORK", n)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "EXECUTOR_BUILD_NETWORK") {
				t.Fatalf("EXECUTOR_BUILD_NETWORK=%s loaded: err = %v", n, err)
			}
		})
	}
}
