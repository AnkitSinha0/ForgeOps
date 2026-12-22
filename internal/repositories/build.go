package repositories

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AnkitSinha0/forgeops/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type BuildRepository interface {
	// Create inserts b with status queued, whatever b.Status says.
	Create(ctx context.Context, b *models.Build) error
	FindByID(ctx context.Context, tenantID, id uuid.UUID) (*models.Build, error)
	// ListByProject returns the newest builds first, at most limit of them.
	ListByProject(ctx context.Context, tenantID, projectID uuid.UUID, limit int) ([]models.Build, error)

	// The three transitions. Each is one conditional UPDATE: it only matches a
	// row whose current status allows the move, so two workers racing on the
	// same build can't both win. A loser gets ErrInvalidTransition.

	// MarkBuilding: queued → building, sets StartedAt.
	MarkBuilding(ctx context.Context, tenantID, id uuid.UUID) error
	// MarkSucceeded: building → succeeded, sets ImageRef and FinishedAt.
	MarkSucceeded(ctx context.Context, tenantID, id uuid.UUID, imageRef string) error
	// MarkFailed: queued or building → failed, sets Error and FinishedAt.
	MarkFailed(ctx context.Context, tenantID, id uuid.UUID, reason string) error

	// CreateForDelivery inserts b (queued) unless the project already has a build for
	// b.DeliveryID. Either way it returns the build that holds that delivery, and
	// created says which happened. b.DeliveryID must be set.
	CreateForDelivery(ctx context.Context, b *models.Build) (stored *models.Build, created bool, err error)
	// ClaimNextQueued moves one queued build to building and returns it, with
	// Attempts already counting this claim. Tenants take turns: the build comes from
	// the tenant whose last build started longest ago, and within a tenant the oldest
	// goes first. ErrNotFound when nothing is queued. Two executors calling it at once
	// never get the same build.
	//
	// The claim is a lease. The executor renews it with Heartbeat and ends it with
	// FinishAttempt or ReleaseAttempt, always passing the attempt number it claimed
	// with. Those calls only match while the build is still building on that attempt,
	// so an executor whose lease was taken away gets ErrInvalidTransition instead of
	// overwriting the attempt that replaced it.
	ClaimNextQueued(ctx context.Context) (*models.Build, error)
	// Heartbeat renews the lease. ErrInvalidTransition means the lease is gone: the
	// executor must stop working on the build.
	Heartbeat(ctx context.Context, tenantID, id uuid.UUID, attempt int) error
	// SucceedAttempt: building → succeeded on this attempt, sets ImageRef.
	SucceedAttempt(ctx context.Context, tenantID, id uuid.UUID, attempt int, imageRef string) error
	// FailAttempt: building → failed on this attempt, sets Error.
	FailAttempt(ctx context.Context, tenantID, id uuid.UUID, attempt int, reason string) error
	// ReleaseAttempt hands a build back unfinished (the executor is shutting down):
	// building → queued if it has been claimed fewer than maxAttempts times, otherwise
	// building → failed with reason. It reports whether the build was requeued.
	ReleaseAttempt(ctx context.Context, tenantID, id uuid.UUID, attempt, maxAttempts int, reason string) (requeued bool, err error)
	// RequeueStale does what ReleaseAttempt does, for every building row whose
	// heartbeat is older than cutoff (its executor died). It returns how many were
	// requeued and how many failed.
	RequeueStale(ctx context.Context, cutoff time.Time, maxAttempts int, reason string) (requeued, failed int, err error)
	// AttemptLive reports whether the build is building on this attempt. It is the
	// executor's own question about its resources (build daemons), so it is not
	// tenant-scoped, like ClaimNextQueued.
	AttemptLive(ctx context.Context, id uuid.UUID, attempt int) (bool, error)
}

type buildRepo struct{ db *gorm.DB }

var _ BuildRepository = (*buildRepo)(nil)

func NewBuildRepository(db *gorm.DB) BuildRepository { return &buildRepo{db: db} }

func (r *buildRepo) Create(ctx context.Context, b *models.Build) error {
	b.Status = models.BuildQueued
	return writeErr(r.db.WithContext(ctx).Create(b).Error)
}

func (r *buildRepo) FindByID(ctx context.Context, tenantID, id uuid.UUID) (*models.Build, error) {
	var b models.Build
	if err := r.db.WithContext(ctx).Where("tenant_id = ? AND id = ?", tenantID, id).Take(&b).Error; err != nil {
		return nil, writeErr(err)
	}
	return &b, nil
}

func (r *buildRepo) ListByProject(ctx context.Context, tenantID, projectID uuid.UUID, limit int) ([]models.Build, error) {
	var bs []models.Build
	// id breaks ties between builds created in the same microsecond, so the
	// order is fully determined.
	err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND project_id = ?", tenantID, projectID).
		Order("created_at DESC, id").Limit(limit).Find(&bs).Error
	return bs, writeErr(err)
}

func (r *buildRepo) MarkBuilding(ctx context.Context, tenantID, id uuid.UUID) error {
	now := r.db.NowFunc()
	return r.transition(ctx, tenantID, id, []models.BuildStatus{models.BuildQueued},
		map[string]any{"status": models.BuildBuilding, "started_at": now, "updated_at": now,
			"heartbeat_at": now, "attempts": gorm.Expr("attempts + 1")})
}

// MarkSucceeded refuses an empty image: "succeeded" is what makes a build deployable,
// and a deployment of nothing would fail far from the cause. Migration 0003 enforces
// the same rule in the database.
func (r *buildRepo) MarkSucceeded(ctx context.Context, tenantID, id uuid.UUID, imageRef string) error {
	if strings.TrimSpace(imageRef) == "" {
		return ErrInvalid
	}
	now := r.db.NowFunc()
	return r.transition(ctx, tenantID, id, []models.BuildStatus{models.BuildBuilding},
		map[string]any{"status": models.BuildSucceeded, "image_ref": imageRef, "finished_at": now, "updated_at": now})
}

// maxBuildErrorBytes bounds a stored failure reason. Reasons come from build output,
// which a tenant controls.
const maxBuildErrorBytes = 4096

// MarkFailed never refuses a reason: an executor reporting a failure must always be
// able to record it, or the build would sit in "building" forever. So the reason is
// cleaned instead: NUL bytes (which Postgres text can't hold) are dropped and the
// rest is cut to maxBuildErrorBytes on a UTF-8 boundary.
func (r *buildRepo) MarkFailed(ctx context.Context, tenantID, id uuid.UUID, reason string) error {
	now := r.db.NowFunc()
	return r.transition(ctx, tenantID, id, []models.BuildStatus{models.BuildQueued, models.BuildBuilding},
		map[string]any{"status": models.BuildFailed, "error": boundedReason(reason), "finished_at": now, "updated_at": now})
}

func boundedReason(s string) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "�")
	if len(s) <= maxBuildErrorBytes {
		return s
	}
	cut := maxBuildErrorBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (r *buildRepo) CreateForDelivery(ctx context.Context, b *models.Build) (*models.Build, bool, error) {
	if b.DeliveryID == nil {
		return nil, false, ErrInvalid
	}
	b.Status = models.BuildQueued
	// ON CONFLICT DO NOTHING, not "SELECT then INSERT": two copies of one delivery
	// arriving together would both see nothing and both insert. The conflict target
	// repeats the index's WHERE, because Postgres only matches a partial unique index
	// when the statement names its predicate.
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:     []clause.Column{{Name: "project_id"}, {Name: "delivery_id"}},
		TargetWhere: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "delivery_id IS NOT NULL"}}},
		DoNothing:   true,
	}).Create(b)
	if res.Error != nil {
		return nil, false, writeErr(res.Error)
	}
	if res.RowsAffected == 1 {
		return b, true, nil
	}
	var existing models.Build
	err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND project_id = ? AND delivery_id = ?", b.TenantID, b.ProjectID, *b.DeliveryID).
		Take(&existing).Error
	if err != nil {
		return nil, false, writeErr(err)
	}
	return &existing, false, nil
}

// ClaimNextQueued picks and moves a build in one statement. Three parts, three jobs:
//
//   - "AND status = 'queued'" on the outer UPDATE is what makes a claim exclusive.
//     If two executors pick the same row, the second one's UPDATE waits for the
//     first to commit, then re-checks its WHERE against the new row (Postgres does
//     this for an UPDATE under READ COMMITTED), sees building, and matches nothing.
//   - FOR UPDATE SKIP LOCKED is only for throughput: it makes the second executor
//     pick the next row instead of waiting on the first one's and coming back empty.
//   - The ORDER BY is the fairness. Ordering by created_at alone is one global FIFO:
//     a tenant that queues 100 builds makes everyone else wait for all of them
//     (audit 2026-12-21, A1). Ordering first by the tenant's most recent started_at
//     serves tenants in turn: once a tenant's build starts, every tenant that has
//     waited longer goes first. A tenant that never built sorts first (NULLS FIRST).
//
// Redis only rings a doorbell (internal/queue); which build runs next is decided here,
// because only Postgres sees every queued build of every tenant at once.
func (r *buildRepo) ClaimNextQueued(ctx context.Context) (*models.Build, error) {
	now := r.db.NowFunc()
	var claimed []models.Build
	err := r.db.WithContext(ctx).Raw(`
		UPDATE builds SET status = ?, started_at = ?, updated_at = ?, heartbeat_at = ?, attempts = attempts + 1
		WHERE status = ? AND id = (
			SELECT q.id FROM builds q
			WHERE q.status = ?
			ORDER BY (SELECT max(s.started_at) FROM builds s WHERE s.tenant_id = q.tenant_id) NULLS FIRST,
			         q.created_at, q.id
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING *`,
		models.BuildBuilding, now, now, now, models.BuildQueued, models.BuildQueued).Scan(&claimed).Error
	if err != nil {
		return nil, writeErr(err)
	}
	if len(claimed) == 0 {
		return nil, ErrNotFound
	}
	return &claimed[0], nil
}

func (r *buildRepo) Heartbeat(ctx context.Context, tenantID, id uuid.UUID, attempt int) error {
	now := r.db.NowFunc()
	return r.attemptTransition(ctx, tenantID, id, attempt, map[string]any{"heartbeat_at": now})
}

func (r *buildRepo) SucceedAttempt(ctx context.Context, tenantID, id uuid.UUID, attempt int, imageRef string) error {
	if strings.TrimSpace(imageRef) == "" {
		return ErrInvalid
	}
	now := r.db.NowFunc()
	return r.attemptTransition(ctx, tenantID, id, attempt, map[string]any{"status": models.BuildSucceeded,
		"image_ref": imageRef, "heartbeat_at": nil, "finished_at": now, "updated_at": now})
}

func (r *buildRepo) FailAttempt(ctx context.Context, tenantID, id uuid.UUID, attempt int, reason string) error {
	now := r.db.NowFunc()
	return r.attemptTransition(ctx, tenantID, id, attempt, map[string]any{"status": models.BuildFailed,
		"error": boundedReason(reason), "heartbeat_at": nil, "finished_at": now, "updated_at": now})
}

// releaseSQL hands building rows back: to queued while they have attempts left, to
// failed once they don't. The caller adds the WHERE that picks the rows. started_at
// is kept: it records when the tenant was last served, which is what the claim's
// fairness reads, and the next claim overwrites it anyway.
const releaseSQL = `
	UPDATE builds SET
		status       = CASE WHEN attempts < @max THEN 'queued' ELSE 'failed' END,
		error        = CASE WHEN attempts < @max THEN '' ELSE @reason END,
		finished_at  = CASE WHEN attempts < @max THEN NULL ELSE CAST(@now AS timestamptz) END,
		heartbeat_at = NULL,
		updated_at   = @now
	WHERE status = 'building' AND `

func (r *buildRepo) ReleaseAttempt(ctx context.Context, tenantID, id uuid.UUID, attempt, maxAttempts int, reason string) (bool, error) {
	var rows []models.Build
	err := r.db.WithContext(ctx).Raw(releaseSQL+`tenant_id = @tenant AND id = @id AND attempts = @attempt RETURNING *`,
		map[string]any{"max": maxAttempts, "reason": boundedReason(reason), "now": r.db.NowFunc(),
			"tenant": tenantID, "id": id, "attempt": attempt}).Scan(&rows).Error
	if err != nil {
		return false, writeErr(err)
	}
	if len(rows) == 0 {
		if _, err := r.FindByID(ctx, tenantID, id); err != nil {
			return false, err
		}
		return false, ErrInvalidTransition
	}
	return rows[0].Status == models.BuildQueued, nil
}

// RequeueStale treats a missing heartbeat as stale too: a row claimed before
// migration 0005 has none, and its executor (Phase 3's poller) is gone.
func (r *buildRepo) RequeueStale(ctx context.Context, cutoff time.Time, maxAttempts int, reason string) (int, int, error) {
	var rows []models.Build
	err := r.db.WithContext(ctx).Raw(releaseSQL+`(heartbeat_at IS NULL OR heartbeat_at < @cutoff) RETURNING *`,
		map[string]any{"max": maxAttempts, "reason": boundedReason(reason), "now": r.db.NowFunc(),
			"cutoff": cutoff}).Scan(&rows).Error
	if err != nil {
		return 0, 0, writeErr(err)
	}
	var requeued, failed int
	for _, b := range rows {
		if b.Status == models.BuildQueued {
			requeued++
		} else {
			failed++
		}
	}
	return requeued, failed, nil
}

func (r *buildRepo) AttemptLive(ctx context.Context, id uuid.UUID, attempt int) (bool, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&models.Build{}).
		Where("id = ? AND status = ? AND attempts = ?", id, models.BuildBuilding, attempt).Count(&n).Error
	return n > 0, writeErr(err)
}

// attemptTransition applies set only while the build is building on this attempt.
func (r *buildRepo) attemptTransition(ctx context.Context, tenantID, id uuid.UUID, attempt int, set map[string]any) error {
	res := r.db.WithContext(ctx).Model(&models.Build{}).
		Where("tenant_id = ? AND id = ? AND status = ? AND attempts = ?", tenantID, id, models.BuildBuilding, attempt).
		Updates(set)
	if res.Error != nil {
		return writeErr(res.Error)
	}
	if res.RowsAffected == 1 {
		return nil
	}
	if _, err := r.FindByID(ctx, tenantID, id); err != nil {
		return err
	}
	return ErrInvalidTransition
}

// transition applies set only if the build is currently in one of from.
func (r *buildRepo) transition(ctx context.Context, tenantID, id uuid.UUID, from []models.BuildStatus, set map[string]any) error {
	res := r.db.WithContext(ctx).Model(&models.Build{}).
		Where("tenant_id = ? AND id = ? AND status IN ?", tenantID, id, from).
		Updates(set)
	if res.Error != nil {
		return writeErr(res.Error)
	}
	if res.RowsAffected == 1 {
		return nil
	}
	// No row matched: either the build doesn't exist (in this tenant), or it is
	// in the wrong status. A second query tells the two apart.
	if _, err := r.FindByID(ctx, tenantID, id); err != nil {
		return err
	}
	return ErrInvalidTransition
}
