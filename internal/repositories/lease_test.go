package repositories

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/models"
)

// queueBuild adds one more queued build to the fixture's project.
func queueBuild(t *testing.T, builds BuildRepository, f fixture) *models.Build {
	t.Helper()
	b := &models.Build{TenantID: f.tenant.ID, ProjectID: f.project.ID, CommitSHA: strings.Repeat("b", 40), Branch: "main"}
	must(t, builds.Create(context.Background(), b))
	return b
}

func claim(t *testing.T, builds BuildRepository) *models.Build {
	t.Helper()
	b, err := builds.ClaimNextQueued(context.Background())
	must(t, err)
	return b
}

// A tenant that queues many builds doesn't make another tenant wait for all of them:
// the claim alternates between tenants.
func TestClaimServesTenantsInTurn(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	builds := NewBuildRepository(db)
	busy := newFixture(t, db, "busy") // one queued build already
	for range 4 {
		queueBuild(t, builds, busy)
	}
	time.Sleep(2 * time.Millisecond) // the quiet tenant's build is strictly newer
	quiet := newFixture(t, db, "quiet")

	first := claim(t, builds)
	second := claim(t, builds)
	if first.TenantID == second.TenantID {
		t.Fatalf("the first two claims both went to tenant %s; a newer build of the other tenant waited", first.TenantID)
	}
	if second.TenantID != quiet.tenant.ID && first.TenantID != quiet.tenant.ID {
		t.Fatal("the quiet tenant's build was not among the first two claims")
	}
	// Within one tenant, the oldest build goes first.
	if first.TenantID == busy.tenant.ID && first.ID != busy.build.ID {
		t.Errorf("busy tenant's first claim was %s, want its oldest build %s", first.ID, busy.build.ID)
	}
	// Every claim counts as an attempt and starts a heartbeat.
	if first.Attempts != 1 || first.HeartbeatAt == nil {
		t.Errorf("claimed build: attempts %d heartbeat %v, want 1 and set", first.Attempts, first.HeartbeatAt)
	}
}

// The attempt number fences every move out of building: an executor that lost its
// lease can't overwrite the attempt that replaced it.
func TestLeaseIsFencedByAttempt(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	builds := NewBuildRepository(db)
	f := newFixture(t, db, "acme")
	ctx := context.Background()

	old := claim(t, builds) // attempt 1
	// Its executor stalls; the reaper hands the build back and another executor claims it.
	requeued, failed, err := builds.RequeueStale(ctx, time.Now().Add(time.Hour), 3, "lost")
	must(t, err)
	if requeued != 1 || failed != 0 {
		t.Fatalf("RequeueStale = %d requeued, %d failed; want 1, 0", requeued, failed)
	}
	current := claim(t, builds) // attempt 2
	if current.ID != old.ID || current.Attempts != 2 {
		t.Fatalf("reclaimed %s attempt %d, want %s attempt 2", current.ID, current.Attempts, old.ID)
	}

	// The stalled executor wakes up: every call it makes is refused.
	wantErr(t, builds.Heartbeat(ctx, f.tenant.ID, old.ID, 1), ErrInvalidTransition)
	wantErr(t, builds.SucceedAttempt(ctx, f.tenant.ID, old.ID, 1, "registry/x@sha256:"+strings.Repeat("0", 64)), ErrInvalidTransition)
	wantErr(t, builds.FailAttempt(ctx, f.tenant.ID, old.ID, 1, "stale"), ErrInvalidTransition)
	_, err = builds.ReleaseAttempt(ctx, f.tenant.ID, old.ID, 1, 3, "stale")
	wantErr(t, err, ErrInvalidTransition)

	// The current attempt is unaffected and finishes normally.
	must(t, builds.Heartbeat(ctx, f.tenant.ID, old.ID, 2))
	must(t, builds.SucceedAttempt(ctx, f.tenant.ID, old.ID, 2, "registry/x@sha256:"+strings.Repeat("1", 64)))
	got, err := builds.FindByID(ctx, f.tenant.ID, old.ID)
	must(t, err)
	if got.Status != models.BuildSucceeded || got.HeartbeatAt != nil || got.FinishedAt == nil {
		t.Errorf("after success: status %s heartbeat %v finished %v", got.Status, got.HeartbeatAt, got.FinishedAt)
	}
	// Another tenant can't touch it, even with the right attempt.
	other := newFixture(t, db, "other")
	wantErr(t, builds.Heartbeat(ctx, other.tenant.ID, old.ID, 2), ErrNotFound)
}

// The reaper only touches builds whose heartbeat is old, and gives up after
// maxAttempts claims.
func TestRequeueStaleRespectsHeartbeatAndAttempts(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	builds := NewBuildRepository(db)
	f := newFixture(t, db, "acme")
	ctx := context.Background()

	b := claim(t, builds)
	// A fresh heartbeat: not stale.
	requeued, failed, err := builds.RequeueStale(ctx, time.Now().Add(-time.Minute), 2, "lost")
	must(t, err)
	if requeued+failed != 0 {
		t.Fatalf("a build with a fresh heartbeat was reaped (%d requeued, %d failed)", requeued, failed)
	}
	// Stale on attempt 1 of 2: back to queued, with no error and no finish time.
	_, _, err = builds.RequeueStale(ctx, time.Now().Add(time.Hour), 2, "lost")
	must(t, err)
	got, _ := builds.FindByID(ctx, f.tenant.ID, b.ID)
	if got.Status != models.BuildQueued || got.Error != "" || got.FinishedAt != nil || got.HeartbeatAt != nil {
		t.Fatalf("after first reap: status %s error %q finished %v heartbeat %v", got.Status, got.Error, got.FinishedAt, got.HeartbeatAt)
	}
	// Stale again on attempt 2 of 2: failed, with the reason.
	claim(t, builds)
	requeued, failed, err = builds.RequeueStale(ctx, time.Now().Add(time.Hour), 2, "the executor stopped")
	must(t, err)
	if requeued != 0 || failed != 1 {
		t.Fatalf("second reap = %d requeued, %d failed; want 0, 1", requeued, failed)
	}
	got, _ = builds.FindByID(ctx, f.tenant.ID, b.ID)
	if got.Status != models.BuildFailed || got.Error != "the executor stopped" || got.FinishedAt == nil {
		t.Errorf("after second reap: status %s error %q finished %v", got.Status, got.Error, got.FinishedAt)
	}
}

// ReleaseAttempt (a graceful shutdown) requeues while attempts are left.
func TestReleaseAttempt(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	builds := NewBuildRepository(db)
	f := newFixture(t, db, "acme")
	ctx := context.Background()

	b := claim(t, builds)
	requeued, err := builds.ReleaseAttempt(ctx, f.tenant.ID, b.ID, 1, 2, "shut down")
	must(t, err)
	if !requeued {
		t.Fatal("first release did not requeue")
	}
	b = claim(t, builds)
	requeued, err = builds.ReleaseAttempt(ctx, f.tenant.ID, b.ID, 2, 2, "shut down")
	must(t, err)
	if requeued {
		t.Fatal("release on the last attempt requeued instead of failing")
	}
	got, _ := builds.FindByID(ctx, f.tenant.ID, b.ID)
	if got.Status != models.BuildFailed || got.Error != "shut down" {
		t.Errorf("status %s error %q, want failed / shut down", got.Status, got.Error)
	}
}

func TestAttemptLive(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	builds := NewBuildRepository(db)
	newFixture(t, db, "acme")
	ctx := context.Background()

	b := claim(t, builds)
	for _, c := range []struct {
		attempt int
		want    bool
	}{{1, true}, {2, false}} {
		got, err := builds.AttemptLive(ctx, b.ID, c.attempt)
		must(t, err)
		if got != c.want {
			t.Errorf("AttemptLive(attempt %d) = %v, want %v", c.attempt, got, c.want)
		}
	}
	must(t, builds.FailAttempt(ctx, b.TenantID, b.ID, 1, "done"))
	if got, _ := builds.AttemptLive(ctx, b.ID, 1); got {
		t.Error("a finished build's attempt is still live")
	}
}
