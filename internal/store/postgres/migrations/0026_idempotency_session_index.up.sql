-- The records of one session, found when it is deleted. Built concurrently,
-- as the file's one statement, like the index of their expiry.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idempotency_keys_session ON idempotency_keys (session_id) WHERE session_id IS NOT NULL;
