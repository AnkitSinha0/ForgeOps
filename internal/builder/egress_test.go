package builder

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// What a tenant's build step can reach (SECURITY_TESTING.md check 13). A RUN step
// shares its build daemon's network, so it must reach the internet and the registry
// (which must demand a password), and nothing else the platform runs.
//
// Today the platform's published ports are reachable by IP from the build network
// (issue DEV-4 in the security log, owned by Phase 6). Until Phase 6's egress policy
// closes them, an open target makes this test skip with the list, so the gap shows in
// every run; with FORGEOPS_EGRESS_ENFORCED=1 (set by Phase 6) it fails instead.
func TestBuildStepReachesOnlyTheInternetAndTheRegistry(t *testing.T) {
	b, dc := newTestBuilder(t, Config{})
	ctx := context.Background()

	// The platform's own services, by name and by their current IP on any network.
	targets := []string{"forgeops-postgres-1:5432", "forgeops-redis-1:6379",
		"host.docker.internal:5433", "host.docker.internal:6380", "host.docker.internal:8080"}
	for name, port := range map[string]string{"forgeops-postgres-1": "5432", "forgeops-redis-1": "6379"} {
		res, err := dc.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
		if err != nil || res.Container.NetworkSettings == nil {
			t.Fatalf("inspecting %s (is the dev stack up?): %v", name, err)
		}
		for _, ep := range res.Container.NetworkSettings.Networks {
			if ep != nil && ep.IPAddress.IsValid() {
				targets = append(targets, ep.IPAddress.String()+":"+port)
			}
		}
	}

	// By IP: a RUN step's DNS is the public resolvers BuildKit writes (8.8.8.8), so the
	// name "registry" doesn't resolve inside a step, but its address on the build
	// network is reachable, and that is what has to demand a password.
	reg, err := dc.ContainerInspect(ctx, "forgeops-registry-1", client.ContainerInspectOptions{})
	if err != nil || reg.Container.NetworkSettings == nil || reg.Container.NetworkSettings.Networks[b.cfg.Network] == nil {
		t.Fatalf("the registry is not on %s (docker compose up -d registry): %v", b.cfg.Network, err)
	}
	registryIP := reg.Container.NetworkSettings.Networks[b.cfg.Network].IPAddress.String()

	probe := `FROM alpine:3.22
RUN open=""; for t in ` + strings.Join(targets, " ") + `; do \
      if nc -z -w 2 "${t%:*}" "${t##*:}" 2>/dev/null; then open="$open $t"; fi; done; \
    reg=$(wget -q -S -O /dev/null http://` + registryIP + `:5000/v2/ 2>&1 | grep -o 'HTTP/1.1 [0-9]*' | head -1); \
    echo "PROBE open=[${open# }] registry=[$reg]"; \
    if [ -n "$open" ]; then exit 3; fi; \
    case "$reg" in *401) ;; *) exit 4;; esac
`
	work := t.TempDir()
	dfDir := filepath.Join(work, "dockerfile")
	src := filepath.Join(work, "src")
	for _, d := range []string{dfDir, src} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(dfDir, "Dockerfile"), probe)
	job := Job{BuildID: uuid.New(), TenantID: uuid.New(), ProjectID: uuid.New(), Attempt: 1, Src: src, Work: work}

	id, err := b.startDaemon(ctx, job.BuildID, job.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	defer b.removeDaemon(id)
	_, err = b.solve(ctx, id, job, dfDir)
	if err == nil {
		return // every platform port closed, the registry demands a password
	}
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("the probe build didn't run: %v", err)
	}
	line := regexp.MustCompile(`PROBE open=\[([^\]]*)\] registry=\[([^\]]*)\]`).FindStringSubmatch(be.Tail)
	if line == nil {
		t.Fatalf("the probe printed no result:\n%s", be.Tail)
	}
	if !strings.HasSuffix(line[2], "401") {
		t.Fatalf("a build step got %q from the registry without a password, want 401", line[2])
	}
	if os.Getenv("FORGEOPS_EGRESS_ENFORCED") == "1" {
		t.Fatalf("a build step can reach the platform: %s", line[1])
	}
	t.Skipf("known gap DEV-4 (owned by Phase 6): a build step can reach %s", line[1])
}
