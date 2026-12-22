-- 0005_build_leases: Phase 4, the executor's claim becomes a lease.

-- attempts counts claims. It is also the fencing token: an executor may only move
-- the build out of building while attempts still equals the number it claimed with,
-- so an executor that lost its lease (it stalled, the build was requeued and claimed
-- again) can't overwrite the new attempt's result.
ALTER TABLE builds ADD COLUMN attempts integer NOT NULL DEFAULT 0
    CONSTRAINT builds_attempts_nonnegative CHECK (attempts >= 0);

-- heartbeat_at is renewed by the executor while a build runs. A building row whose
-- heartbeat is too old belongs to an executor that died, and goes back to queued.
ALTER TABLE builds ADD COLUMN heartbeat_at timestamptz;

-- The claim serves tenants in turn: the next build comes from the tenant whose last
-- build started longest ago. This index answers "when did tenant T last start a build".
CREATE INDEX builds_tenant_started ON builds (tenant_id, started_at DESC);

-- The reaper looks only at building rows.
CREATE INDEX builds_building_heartbeat ON builds (heartbeat_at) WHERE status = 'building';
