-- The self-requeueing backup_schedule system job.

-- name: InsertJobAtIfNoneQueued :one
-- Queue a system job to run no earlier than run_after, unless one of that type
-- is already waiting. A job that is running does not count, so the running tick
-- can queue the next one.
INSERT INTO jobs (type, payload, run_after)
SELECT @type::text, @payload::jsonb, @run_after::timestamptz
WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE type = @type::text AND status = 'queued')
RETURNING id;
