-- The records a prune removes, found by the time they expire. The index is
-- built concurrently, so a running installation's requests are not held
-- while it builds; it is the file's one statement, since a concurrent build
-- runs outside a transaction.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idempotency_keys_expiry ON idempotency_keys (expires_at);
