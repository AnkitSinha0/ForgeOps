-- 0004_webhooks: Phase 3, GitHub push webhooks and the executor's clone step.

-- Each project has its own webhook secret, sealed like env var values
-- (version | nonce | ciphertext+tag, bound to the row). It has to be stored
-- reversibly, unlike API keys: checking an HMAC needs the secret itself, not a hash
-- of it. NULL for projects created before this migration. Their webhooks are refused
-- until the secret is rotated, which creates one.
ALTER TABLE projects ADD COLUMN webhook_secret bytea;

-- GitHub's X-GitHub-Delivery ID. A redelivery of a push carries the same ID, so the
-- unique index turns it into a no-op instead of a second build. NULL for builds that
-- didn't come from a webhook.
ALTER TABLE builds ADD COLUMN delivery_id text
    CONSTRAINT builds_delivery_id_shape CHECK (delivery_id ~ '^[0-9A-Za-z-]{1,64}$');
CREATE UNIQUE INDEX builds_project_delivery ON builds (project_id, delivery_id)
    WHERE delivery_id IS NOT NULL;

-- The executor claims the oldest queued build. Without this index the claim scans
-- every build ever made; with it, only the queued ones.
CREATE INDEX builds_queued_created ON builds (created_at, id) WHERE status = 'queued';
