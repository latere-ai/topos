-- The session an answer tells of, whose delete removes the record (spec
-- 040); null for an answer about no session, and for a record written
-- before the column, which its expiry removes.
ALTER TABLE idempotency_keys ADD COLUMN session_id text;
