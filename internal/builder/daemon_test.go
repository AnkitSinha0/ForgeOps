package builder

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/AnkitSinha0/forgeops/internal/git"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// recordingDocker captures the daemon's create request and refuses to start it, so
// Build stops right after. Every other call is unused here.
type recordingDocker struct {
	Docker
	created *client.ContainerCreateOptions
	removed []string
}

var errNoStart = errors.New("not starting in this test")

func (d *recordingDocker) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	d.created = &o
	return client.ContainerCreateResult{ID: "c1"}, nil
}

func (d *recordingDocker) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	return client.ContainerStartResult{}, errNoStart
}

func (d *recordingDocker) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	d.removed = append(d.removed, id)
	return client.ContainerRemoveResult{}, nil
}

// The daemon container is created with nothing from the executor's environment, the
// configured limits, only the security relaxations rootless BuildKit needs, and
// labels that tie it to one build attempt. (End to end, a leaked variable would not
// reach a RUN step either, because BuildKit doesn't pass its own environment to
// steps: a mutation that leaked SECRETS_KEYS into the daemon was not caught by
// TestBuildPushesAnImageAndKeepsSecretsOut. This test guards the first layer itself.)
func TestDaemonIsCreatedWithNoEnvironmentAndItsLimits(t *testing.T) {
	t.Setenv("SECRETS_KEYS", "1:leak-test")
	d := &recordingDocker{}
	b := New(d, Config{MemoryBytes: 512 << 20, NanoCPUs: 1.5e9, Pids: 100, Network: "net-x"}, zap.NewNop())
	buildID := uuid.New()
	_, err := b.Build(context.Background(), Job{BuildID: buildID, Attempt: 3, Work: t.TempDir(),
		Strategy: git.Strategy{Framework: git.FrameworkGo}})
	if !errors.Is(err, errNoStart) {
		t.Fatalf("Build = %v, want the start failure", err)
	}
	o := d.created
	if o == nil {
		t.Fatal("no container was created")
	}
	if len(o.Config.Env) != 0 {
		t.Errorf("daemon environment = %q, want none", o.Config.Env)
	}
	r := o.HostConfig.Resources
	if r.Memory != 512<<20 || r.MemorySwap != 512<<20 || r.NanoCPUs != 1.5e9 || r.PidsLimit == nil || *r.PidsLimit != 100 {
		t.Errorf("limits = memory %d swap %d cpus %d pids %v", r.Memory, r.MemorySwap, r.NanoCPUs, r.PidsLimit)
	}
	if string(o.HostConfig.NetworkMode) != "net-x" {
		t.Errorf("network = %q", o.HostConfig.NetworkMode)
	}
	if o.HostConfig.Privileged {
		t.Error("the daemon is privileged")
	}
	if !slices.Equal(o.HostConfig.SecurityOpt, []string{"seccomp=unconfined", "apparmor=unconfined"}) {
		t.Errorf("security options = %q", o.HostConfig.SecurityOpt)
	}
	if o.HostConfig.MaskedPaths == nil || len(o.HostConfig.MaskedPaths) != 0 {
		t.Errorf("masked paths = %#v, want an empty non-nil list", o.HostConfig.MaskedPaths)
	}
	if o.Config.Labels[labelBuildID] != buildID.String() || o.Config.Labels[labelAttempt] != "3" ||
		o.Config.Labels[labelRole] != roleDaemon {
		t.Errorf("labels = %v", o.Config.Labels)
	}
	if !slices.Equal(d.removed, []string{"c1"}) {
		t.Errorf("a daemon that failed to start was not removed: %v", d.removed)
	}
}
