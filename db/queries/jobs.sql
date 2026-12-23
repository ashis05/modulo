-- name: ClaimJob :one
-- Claim the oldest runnable queued job. SKIP LOCKED lets several claimers
-- run side by side. When skip_slot_types is true the caller has no free build
-- slot, so build and prune_build_cache jobs stay queued.
UPDATE jobs SET
    status = 'running', attempts = attempts + 1, locked_by = @agent_id,
    locked_at = now(), heartbeat_at = now(), updated_at = now()
WHERE id = (
    SELECT id FROM jobs
    WHERE status = 'queued' AND run_after <= now()
      AND (NOT @skip_slot_types::bool OR type NOT IN ('build', 'prune_build_cache'))
    ORDER BY run_after, id
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING *;

-- name: HeartbeatJob :execrows
-- Zero rows means this agent no longer owns the job (the reaper took it).
UPDATE jobs SET heartbeat_at = now(), updated_at = now()
WHERE id = $1 AND status = 'running' AND locked_by = $2;

-- name: CompleteJob :exec
UPDATE jobs SET status = 'succeeded', finished_at = now(), updated_at = now(), error = NULL
WHERE id = @id AND status = 'running' AND locked_by = @agent_id;

-- name: RetryJob :exec
-- Back to the queue after a job error. delay_secs is the jittered back-off
-- worked out by the agent.
UPDATE jobs SET status = 'queued', run_after = now() + make_interval(secs => @delay_secs::float8),
    locked_by = NULL, locked_at = NULL, heartbeat_at = NULL,
    error = @error::text, updated_at = now()
WHERE id = @id AND status = 'running' AND locked_by = @agent_id;

-- name: FailJob :exec
-- Give up: out of attempts, or an error that must not be retried.
UPDATE jobs SET status = 'failed', finished_at = now(),
    locked_by = NULL, locked_at = NULL, heartbeat_at = NULL,
    error = @error::text, updated_at = now()
WHERE id = @id AND status = 'running' AND locked_by = @agent_id;

-- name: RequeueJobUncounted :exec
-- Graceful shutdown: put the job back without spending an attempt.
UPDATE jobs SET status = 'queued', attempts = GREATEST(attempts - 1, 0),
    locked_by = NULL, locked_at = NULL, heartbeat_at = NULL,
    error = 'agent shutting down', updated_at = now()
WHERE id = @id AND status = 'running' AND locked_by = @agent_id;

-- name: ReapStaleJobs :many
-- Jobs whose agent stopped heartbeating go back in the queue, or fail when
-- out of attempts.
UPDATE jobs SET
    status = CASE WHEN attempts >= max_attempts THEN 'failed' ELSE 'queued' END,
    finished_at = CASE WHEN attempts >= max_attempts THEN now() ELSE NULL END,
    locked_by = NULL, locked_at = NULL, heartbeat_at = NULL,
    error = 'heartbeat lost', updated_at = now()
WHERE status = 'running' AND heartbeat_at < now() - make_interval(secs => @stale_seconds::float8)
RETURNING id, type, payload, status;

-- name: InsertJob :one
INSERT INTO jobs (type, payload, project_id, requested_by)
VALUES ($1, $2, $3, $4)
RETURNING id;

-- name: InsertPeriodicJobIfDue :one
-- For periodic jobs: queue one unless one is already waiting or running, or
-- one succeeded within min_interval_secs. One statement, so two agent
-- restarts cannot double-insert.
INSERT INTO jobs (type, payload)
SELECT @type::text, @payload::jsonb
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text
      AND (status IN ('queued', 'running')
           OR (status = 'succeeded'
               AND finished_at > now() - make_interval(secs => @min_interval_secs::float8)))
)
RETURNING id;

-- name: InsertJobIfNoneQueued :one
-- For periodic jobs: queue one only when none of that type is waiting.
INSERT INTO jobs (type, payload)
SELECT @type::text, @payload::jsonb
WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE type = @type::text AND status = 'queued')
RETURNING id;

-- name: UpsertAgentHeartbeat :exec
INSERT INTO agent_heartbeats (agent_id, version, running_builds)
VALUES ($1, $2, $3)
ON CONFLICT (agent_id) DO UPDATE
SET version = EXCLUDED.version, running_builds = EXCLUDED.running_builds, last_seen_at = now();
