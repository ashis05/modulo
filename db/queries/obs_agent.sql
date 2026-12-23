-- Observability queries for the agent's request handlers and sweeper.
-- No log text, search text or metric values pass through here.

-- name: DatabaseContainerNameTaken :one
-- True when a name is any deployment's container, or belongs to a managed
-- database other than except_database_id. The "taken by someone else" check of a
-- database's selector (the app side is ContainerNameInUse).
SELECT EXISTS (SELECT 1 FROM deployments WHERE container_name = @name::text)
    OR EXISTS (SELECT 1 FROM databases WHERE container_name = @name::text AND id <> @except_database_id::uuid) AS taken;

-- name: GetObsRequestCancel :one
SELECT status, cancel_requested FROM obs_requests WHERE id = $1;

-- name: CountObsRequestsSince :one
-- A user's requests created since a time (the 30 a minute limit). Counts the
-- request being handled too.
SELECT count(*)::integer FROM obs_requests WHERE user_id = @user_id AND created_at > @since::timestamptz;

-- name: ListDeploymentLiveMarks :many
-- When each deployment of an app went live inside a range (graph markers).
SELECT id, live_at FROM deployments
WHERE app_id = @app_id AND live_at IS NOT NULL AND live_at >= @since::timestamptz AND live_at < @until::timestamptz
ORDER BY live_at
LIMIT 100;

-- name: ListRuntimeEventMarks :many
-- Crash facts of one target inside a range (graph markers). Exactly one of
-- app_id and database_id is given. No log lines.
SELECT id, kind, occurred_at, deployment_id FROM app_runtime_events
WHERE app_id IS NOT DISTINCT FROM sqlc.narg('app_id') AND database_id IS NOT DISTINCT FROM sqlc.narg('database_id')
  AND occurred_at >= @since::timestamptz AND occurred_at < @until::timestamptz
ORDER BY occurred_at
LIMIT 100;

-- name: EndRunningObsRequestsAtStart :execrows
-- At agent start nothing is running any more: whatever the previous process was
-- doing is over.
UPDATE obs_requests SET status = 'ended', error_code = 'agent_restart', finished_at = @at::timestamptz, sealed_input = NULL
WHERE status = 'running' AND (started_at IS NULL OR started_at <= @at::timestamptz);

-- name: EndStaleObsTails :execrows
-- Open tails the panel stopped bumping (last seen before stale: 30 s ago) or
-- that were made before too_old (30 minutes ago).
UPDATE obs_requests SET status = 'ended', finished_at = @at::timestamptz, sealed_input = NULL,
    error_code = CASE WHEN created_at < @too_old::timestamptz THEN 'timeout' ELSE 'expired' END
WHERE kind = 'tail' AND status IN ('queued', 'running')
  AND (coalesce(last_seen_at, created_at) < @stale::timestamptz OR created_at < @too_old::timestamptz);

-- name: DeleteExpiredObsResults :execrows
DELETE FROM obs_results WHERE expires_at < @at::timestamptz;

-- name: NullStaleObsInputs :execrows
-- A sealed input still there after the request was made before `before` (10 minutes ago).
UPDATE obs_requests SET sealed_input = NULL
WHERE sealed_input IS NOT NULL AND created_at < @before::timestamptz;

-- name: DeleteOldObsRequests :execrows
-- Requests (and, by cascade, their results) made before `before` (30 days ago).
DELETE FROM obs_requests WHERE created_at < @before::timestamptz;

-- name: NullOldRuntimeEventLines :execrows
-- Crash lines are kept 30 days (before = 30 days ago); the facts stay.
UPDATE app_runtime_events SET last_lines = NULL
WHERE last_lines IS NOT NULL AND occurred_at < @before::timestamptz;

-- name: DeleteOldRuntimeEvents :execrows
-- Crash facts are kept 90 days (before = 90 days ago).
DELETE FROM app_runtime_events WHERE occurred_at < @before::timestamptz;

-- name: DeleteOldObsJobs :execrows
-- Finished (succeeded, failed or cancelled) logs_query, metrics_query and
-- logs_tail jobs that ended before `before` (1 day ago), at most 1000 a call.
-- Nothing else is touched: no other job type, nothing queued or running. Nothing
-- references jobs. jobs_obs_sweep_idx serves the scan.
DELETE FROM jobs WHERE id IN (
    SELECT id FROM jobs
    WHERE type IN ('logs_query', 'metrics_query', 'logs_tail')
      AND status IN ('succeeded', 'failed', 'cancelled')
      AND finished_at < @before::timestamptz
    ORDER BY finished_at
    LIMIT 1000
    FOR UPDATE SKIP LOCKED);
