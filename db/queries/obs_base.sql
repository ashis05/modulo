-- Observability queries. No log text, search text or
-- metric values are stored here: input is sealed to the agent, results are
-- sealed to a per-request key the panel holds in memory. The only text is the
-- redacted tail of a crash (app_runtime_events.last_lines).

-- name: InsertObsRequest :one
INSERT INTO obs_requests (project_id, app_id, database_id, user_id, kind, sealed_input, key_id, last_seen_at)
VALUES (@project_id, sqlc.narg('app_id'), sqlc.narg('database_id'), sqlc.narg('user_id'), @kind, @sealed_input, @key_id,
        CASE WHEN @kind::text = 'tail' THEN now() END)
RETURNING id, project_id, app_id, database_id, user_id, kind, status, created_at;

-- name: GetObsRequest :one
SELECT * FROM obs_requests WHERE id = $1;

-- name: ClaimObsRequest :one
-- Queued to running, once. Zero rows: someone else has it, or it was cancelled.
UPDATE obs_requests SET status = 'running', started_at = now()
WHERE id = $1 AND status = 'queued'
RETURNING *;

-- name: NullObsRequestInput :exec
-- As soon as the agent has opened the input.
UPDATE obs_requests SET sealed_input = NULL WHERE id = $1;

-- name: FinishObsRequest :execrows
UPDATE obs_requests SET
    status = @status::text, error_code = sqlc.narg('error_code')::text,
    row_count = sqlc.narg('row_count')::integer, bytes = sqlc.narg('bytes')::integer,
    ms = sqlc.narg('ms')::integer, finished_at = now(), sealed_input = NULL
WHERE id = @id AND status IN ('queued', 'running');

-- name: InsertObsResult :exec
-- ttl_seconds: 120 for a query, 60 for a tail batch.
INSERT INTO obs_results (request_id, seq, sealed_body, expires_at)
VALUES (@request_id, @seq, @sealed_body, now() + make_interval(secs => @ttl_seconds::integer))
ON CONFLICT (request_id, seq) DO NOTHING;

-- name: PurgeObs :exec
-- The sweep: expired results, leftover inputs after 10 minutes, metadata after 30 days.
WITH a AS (UPDATE obs_requests SET sealed_input = NULL WHERE sealed_input IS NOT NULL AND created_at < now() - interval '10 minutes'),
     b AS (DELETE FROM obs_results WHERE expires_at < now())
DELETE FROM obs_requests WHERE created_at < now() - interval '30 days';

-- name: CountOpenObsTails :one
SELECT
    count(*) FILTER (WHERE user_id = sqlc.narg('user_id'))::integer AS for_user,
    count(*) FILTER (WHERE app_id IS NOT DISTINCT FROM sqlc.narg('app_id') AND database_id IS NOT DISTINCT FROM sqlc.narg('database_id'))::integer AS for_target,
    count(*)::integer AS total
FROM obs_requests WHERE kind = 'tail' AND status IN ('queued', 'running');

-- name: InsertRuntimeEvent :one
INSERT INTO app_runtime_events (project_id, app_id, database_id, deployment_id, container_name, kind,
                                exit_code, oom_killed, restart_count, uptime_seconds, occurred_at, last_lines)
VALUES (@project_id, sqlc.narg('app_id'), sqlc.narg('database_id'), sqlc.narg('deployment_id'), @container_name, @kind,
        sqlc.narg('exit_code'), @oom_killed, @restart_count, sqlc.narg('uptime_seconds'), @occurred_at, sqlc.narg('last_lines'))
RETURNING id;

-- name: ListRuntimeEvents :many
-- Newest first, 50 a page. before_id is the cursor (zero for the first page).
-- Exactly one of app_id and database_id is given. last_lines is returned here;
-- the panel only forwards it to holders of logs.view (apps) or database.logs (databases).
SELECT id, deployment_id, container_name, kind, exit_code, oom_killed, restart_count, uptime_seconds, occurred_at, last_lines
FROM app_runtime_events
WHERE app_id IS NOT DISTINCT FROM sqlc.narg('app_id') AND database_id IS NOT DISTINCT FROM sqlc.narg('database_id')
  AND (@before_id::bigint = 0 OR id < @before_id::bigint)
ORDER BY id DESC
LIMIT 50;

-- name: UpsertPlatformStats :exec
INSERT INTO platform_stats (id, sampled_at, disk_total_bytes, disk_free_bytes, images_bytes, build_cache_bytes,
                            volumes_bytes, host_mem_total_bytes, host_mem_avail_bytes, cpu_busy_pct, load1, source_errors)
VALUES (1, now(), sqlc.narg('disk_total_bytes'), sqlc.narg('disk_free_bytes'), sqlc.narg('images_bytes'),
        sqlc.narg('build_cache_bytes'), sqlc.narg('volumes_bytes'), sqlc.narg('host_mem_total_bytes'),
        sqlc.narg('host_mem_avail_bytes'), sqlc.narg('cpu_busy_pct'), sqlc.narg('load1'), @source_errors::text[])
ON CONFLICT (id) DO UPDATE SET
    sampled_at = now(), disk_total_bytes = EXCLUDED.disk_total_bytes, disk_free_bytes = EXCLUDED.disk_free_bytes,
    images_bytes = EXCLUDED.images_bytes, build_cache_bytes = EXCLUDED.build_cache_bytes,
    volumes_bytes = EXCLUDED.volumes_bytes, host_mem_total_bytes = EXCLUDED.host_mem_total_bytes,
    host_mem_avail_bytes = EXCLUDED.host_mem_avail_bytes, cpu_busy_pct = EXCLUDED.cpu_busy_pct,
    load1 = EXCLUDED.load1, source_errors = EXCLUDED.source_errors;

-- name: GetPlatformStats :one
SELECT * FROM platform_stats WHERE id = 1;

-- name: ListAppContainerWindows :many
-- The raw material for an app's log and metric selectors: every deployment of
-- the app that ever had a container, newest first. finished_at is the CUTOVER
-- (or the failure), not the container's stop: the old container keeps running
-- for DEPLOY_GRACE after it, so the caller pads the end. Rows are never pruned
-- while the app exists, and container_name is never cleared.
SELECT id, container_name, status, created_at, started_at, live_at, finished_at
FROM deployments
WHERE app_id = @app_id AND container_name IS NOT NULL AND container_name <> ''
ORDER BY created_at DESC
LIMIT 200;

-- name: GetObsDatabaseTarget :one
-- A database's container name and the start of its window (the row's created_at).
-- A deleted database has no row, so nothing can be asked about it.
SELECT id, project_id, kind, status, container_name, created_at FROM databases WHERE id = @id AND project_id = @project_id;

-- name: ContainerNameInUse :one
-- True when a name is a managed database's container, or belongs to a deployment
-- of any app other than except_app_id (zero uuid for none). A selector builder
-- refuses a name that is also someone else's (an app named "db" can produce
-- modulo-db-<8 hex>, the same shape as a database container).
SELECT EXISTS (SELECT 1 FROM databases WHERE container_name = @name::text)
    OR EXISTS (SELECT 1 FROM deployments WHERE container_name = @name::text AND app_id <> @except_app_id::uuid) AS in_use;
