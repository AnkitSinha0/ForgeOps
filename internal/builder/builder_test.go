package builder

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// These tests start real BuildKit daemons through Docker and push to the dev
// registry (deploy/docker-compose.yml: `docker compose up -d registry`). They run
// only with FORGEOPS_DOCKER_TESTS=1, one at a time: each daemon may use 2 GiB.
func newTestBuilder(t *testing.T, cfg Config) (*Builder, *client.Client) {
	t.Helper()
	if os.Getenv("FORGEOPS_DOCKER_TESTS") != "1" {
		t.Skip("FORGEOPS_DOCKER_TESTS not set")
	}
	dc, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	cfg.Registry = "registry:5000"
	cfg.RegistryUser = "forgeops"
	cfg.RegistryPassword = "forgeops-registry-dev"
	cfg.RegistryInsecure = true
	return New(dc, cfg, zap.NewNop()), dc
}

// nodeJob writes a Node project whose build script is script.
func nodeJob(t *testing.T, script string) Job {
	t.Helper()
	work := t.TempDir()
	src := filepath.Join(work, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := `{"name":"t","version":"1.0.0","private":true,"scripts":{"build":` + jsonString(script) + `,"start":"node -e 1"}}`
	write(t, filepath.Join(src, "package.json"), pkg)
	write(t, filepath.Join(src, "package-lock.json"),
		`{"name":"t","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"t","version":"1.0.0"}}}`)
	return Job{BuildID: uuid.New(), TenantID: uuid.New(), ProjectID: uuid.New(), Src: src, Work: work,
		Strategy: git.Strategy{Framework: git.FrameworkNode, PackageManager: "npm", HasBuildScript: true}}
}

func jsonString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// noDaemonLeft checks that the build's daemon container is gone.
func noDaemonLeft(t *testing.T, dc *client.Client, buildID uuid.UUID) {
	t.Helper()
	list, err := dc.ContainerList(context.Background(), client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("label", labelBuildID+"="+buildID.String()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Errorf("%d build daemon(s) left behind", len(list.Items))
	}
}

var digestRef = regexp.MustCompile(`^registry:5000/[0-9a-f-]{36}/[0-9a-f-]{36}@sha256:[0-9a-f]{64}$`)

// A build pushes an image pinned by digest, and the platform's secrets in the
// executor's environment never reach a build step.
func TestBuildPushesAnImageAndKeepsSecretsOut(t *testing.T) {
	b, dc := newTestBuilder(t, Config{})
	t.Setenv("SECRETS_KEYS", "1:leak-test")
	t.Setenv("DATABASE_DSN", "postgres://leak-test")
	// The build fails (exit 3) if any platform variable is visible to it.
	job := nodeJob(t, `node -e "for (const k of ['SECRETS_KEYS','DATABASE_DSN','REGISTRY_PASSWORD']) if (process.env[k]) process.exit(3)"`)

	ref, err := b.Build(context.Background(), job)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !digestRef.MatchString(ref) || !strings.Contains(ref, job.TenantID.String()+"/"+job.ProjectID.String()) {
		t.Errorf("image ref %q is not <registry>/<tenant>/<project>@sha256:...", ref)
	}
	noDaemonLeft(t, dc, job.BuildID)
}

// A failing step is the tenant's failure: the error carries the end of the output.
func TestBuildFailureCarriesTheOutputTail(t *testing.T) {
	b, dc := newTestBuilder(t, Config{})
	job := nodeJob(t, `node -e "console.log('custom-marker-123'); process.exit(7)"`)

	_, err := b.Build(context.Background(), job)
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v, want *BuildError", err)
	}
	if !strings.Contains(be.Tail, "custom-marker-123") {
		t.Errorf("tail does not show the step's output:\n%s", be.Tail)
	}
	noDaemonLeft(t, dc, job.BuildID)
}

func TestBuildOverTheMemoryLimitIsReportedAsSuch(t *testing.T) {
	b, dc := newTestBuilder(t, Config{MemoryBytes: 256 << 20})
	job := nodeJob(t, `node -e "const a=[]; for(;;) a.push(Buffer.alloc(64*1024*1024, 1))"`)

	_, err := b.Build(context.Background(), job)
	if !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("err = %v, want ErrOutOfMemory", err)
	}
	noDaemonLeft(t, dc, job.BuildID)
}

func TestBuildOverTheTimeLimitIsKilled(t *testing.T) {
	b, dc := newTestBuilder(t, Config{Timeout: 20 * time.Second})
	job := nodeJob(t, `node -e "setTimeout(() => {}, 600000)"`)

	start := time.Now()
	_, err := b.Build(context.Background(), job)
	if !errors.Is(err, ErrTimeout) {
		var be *BuildError
		if errors.As(err, &be) {
			t.Logf("underlying: %v", be.Err)
		}
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if took := time.Since(start); took > 60*time.Second {
		t.Errorf("a 20s limit took %s to enforce", took)
	}
	noDaemonLeft(t, dc, job.BuildID)
}

// Sweep removes only daemons whose attempt is over. One of another executor's live
// builds on the same Docker host must survive this executor's sweep.
func TestSweepKeepsLiveAttempts(t *testing.T) {
	b, dc := newTestBuilder(t, Config{})
	ctx := context.Background()
	live, dead := uuid.New(), uuid.New()
	liveID, err := b.startDaemon(ctx, live, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.removeDaemon(liveID) })
	deadID, err := b.startDaemon(ctx, dead, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.removeDaemon(deadID) })

	err = b.Sweep(ctx, func(_ context.Context, id uuid.UUID, attempt int) (bool, error) {
		// Only the live build's daemon is live; other daemons on this host (from
		// other tests or executors) are reported live too, so this test removes
		// nothing it didn't create.
		return id != dead, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	noDaemonLeft(t, dc, dead)
	list, err := dc.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("label", labelBuildID+"="+live.String()),
	})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("live attempt's daemon: %d found (err %v), want 1", len(list.Items), err)
	}
}

// samples are the smallest project each template accepts (they all built in Phase 4).
var samples = map[string]map[string]string{
	"go": {"go.mod": "module example.com/hello\n\ngo 1.26\n",
		"main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hello\") }\n"},
	"static": {"index.html": "<h1>hi</h1>\n"},
	"npm": {"package.json": nodePackage("npm"),
		"package-lock.json": `{"name":"s","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"s","version":"1.0.0"}}}`},
	"pnpm": {"package.json": nodePackage("pnpm"),
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n\nsettings:\n  autoInstallPeers: true\n  excludeLinksFromLockfile: false\n\nimporters:\n\n  .: {}\n"},
	"yarn": {"package.json": nodePackage("yarn"), "yarn.lock": ""},
	"bun":  {"package.json": nodePackage("bun")},
}

func nodePackage(pm string) string {
	return `{"name":"s","version":"1.0.0","private":true,"scripts":{"build":"node -e \"require('fs').writeFileSync('built.txt','ok')\"","start":"node -e 1"}}`
}

// Every template builds for real, patch step included, and pushes an image pinned by
// digest. Run with -v to get the image references (SECURITY_TESTING.md 7 scans them).
func TestEveryTemplateBuilds(t *testing.T) {
	b, dc := newTestBuilder(t, Config{})
	for name, s := range allStrategies {
		work := t.TempDir()
		src := filepath.Join(work, "src")
		if err := os.MkdirAll(src, 0o755); err != nil {
			t.Fatal(err)
		}
		for f, content := range samples[name] {
			write(t, filepath.Join(src, f), content)
		}
		job := Job{BuildID: uuid.New(), TenantID: uuid.New(), ProjectID: uuid.New(), Attempt: 1,
			Src: src, Work: work, Strategy: s}
		ref, err := b.Build(context.Background(), job)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !digestRef.MatchString(ref) {
			t.Errorf("%s: image ref %q", name, ref)
		}
		t.Logf("%s built: %s", name, ref)
		noDaemonLeft(t, dc, job.BuildID)
	}
}
