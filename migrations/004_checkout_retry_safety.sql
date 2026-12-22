-- A client that loses the response to POST /api/orders must be able to retry
-- without buying twice. The key is scoped to the user; request_hash detects a
-- key being reused for a different basket.
ALTER TABLE orders ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(100);
ALTER TABLE orders ADD COLUMN IF NOT EXISTS request_hash VARCHAR(64);
CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_user_idempotency_key
    ON orders(user_id, idempotency_key);

-- Recovery looks for unfinished sagas with an expired lease every few seconds;
-- finished sagas are nearly every row, so keep them out of the index.
CREATE INDEX IF NOT EXISTS idx_saga_claims_open
    ON saga_claims(lease_expires_at) WHERE status NOT IN ('completed', 'compensated');
CREATE INDEX IF NOT EXISTS idx_outbox_aggregate ON outbox_events(aggregate_id);
