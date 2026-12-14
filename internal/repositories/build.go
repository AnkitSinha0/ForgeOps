package repositories

import (
	"context"
	"strings"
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
	// ClaimNextQueued moves the oldest queued build, of any tenant, to building and
	// returns it. ErrNotFound when nothing is queued. Two executors calling it at
	// once never get the same build.
	ClaimNextQueued(ctx context.Context) (*models.Build, error)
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
		map[string]any{"status": models.BuildBuilding, "started_at": now, "updated_at": now})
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

// ClaimNextQueued picks and moves a build in one statement. Two parts, two jobs:
//
//   - "AND status = 'queued'" on the outer UPDATE is what makes a claim exclusive.
//     If two executors pick the same row, the second one's UPDATE waits for the
//     first to commit, then re-checks its WHERE against the new row (Postgres does
//     this for an UPDATE under READ COMMITTED), sees building, and matches nothing.
//   - FOR UPDATE SKIP LOCKED is only for throughput: it makes the second executor
//     pick the next row instead of waiting on the first one's and coming back empty.
//
// Phase 4 replaces this poll with a Redis Streams queue (DECISIONS.md 2026-11-26), but
// the claim itself stays a conditional move out of queued: the Postgres row remains
// the source of truth.
func (r *buildRepo) ClaimNextQueued(ctx context.Context) (*models.Build, error) {
	now := r.db.NowFunc()
	var claimed []models.Build
	err := r.db.WithContext(ctx).Raw(`
		UPDATE builds SET status = ?, started_at = ?, updated_at = ?
		WHERE status = ? AND id = (
			SELECT id FROM builds WHERE status = ?
			ORDER BY created_at, id
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING *`,
		models.BuildBuilding, now, now, models.BuildQueued, models.BuildQueued).Scan(&claimed).Error
	if err != nil {
		return nil, writeErr(err)
	}
	if len(claimed) == 0 {
		return nil, ErrNotFound
	}
	return &claimed[0], nil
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
