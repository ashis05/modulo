-- Scheduling and GC bookkeeping for the registry prune job.

-- name: InsertJobIfNoneSince :one
-- Weekly jobs: queue one unless one is waiting or running, or one finished
-- (succeeded or failed) since @since. A failed run is not retried until the
-- next weekly slot, so a broken GC cannot restart the registry every hour.
INSERT INTO jobs (type, payload)
SELECT @type::text, @payload::jsonb
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text
      AND (status IN ('queued', 'running')
           OR (status IN ('succeeded', 'failed') AND finished_at > @since::timestamptz))
)
RETURNING id;

-- name: InsertDelayedJobIfNoneQueued :one
-- Re-queue a job to run later (the registry GC waits for deploys to finish).
INSERT INTO jobs (type, payload, run_after)
SELECT @type::text, @payload::jsonb, now() + make_interval(secs => @delay_secs::float8)
WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE type = @type::text AND status = 'queued')
RETURNING id;

-- name: CountImagesPrunedAfterLastGC :one
-- Manifests deleted since the last successful prune_registry run, whose blobs
-- are still on disk. Keeps GC retry-safe: a run that deleted manifests but
-- failed (or was deferred) before garbage-collecting still triggers it next time.
SELECT count(*) FROM builds
WHERE image_pruned_at > COALESCE(
    (SELECT max(finished_at) FROM jobs WHERE type = 'prune_registry' AND status = 'succeeded'),
    'epoch'::timestamptz);
