-- Crash watcher queries. A container's row is found
-- from the DATABASE, never from what its labels say: labels are only checked
-- against the row. No log text passes through here except the redacted
-- last_lines the watcher writes with InsertRuntimeEvent (obs_base.sql).

-- name: GetCrashAppTarget :one
-- The deployment a die event claims to belong to, with its app. The caller
-- checks the labels against slug and project_id and that status is 'live'.
SELECT d.id AS deployment_id, d.status, d.container_name, d.live_at,
       a.id AS app_id, a.slug, a.project_id
FROM deployments d JOIN apps a ON a.id = d.app_id
WHERE d.id = @deployment_id;

-- name: GetCrashDatabaseTarget :one
-- A managed database by its container name (generated from its id).
SELECT id, project_id, status, container_name FROM databases WHERE container_name = @container_name::text;

-- name: ListCrashAppContainers :many
-- Every live app container, for the catch-up.
SELECT d.id AS deployment_id, d.container_name, a.id AS app_id, a.project_id
FROM deployments d JOIN apps a ON a.id = d.app_id
WHERE d.status = 'live' AND d.container_name IS NOT NULL AND d.container_name <> '';

-- name: ListCrashDatabaseContainers :many
-- Every database that should be running, for the catch-up.
SELECT id, project_id, container_name FROM databases WHERE status = 'ready' AND container_name IS NOT NULL;

-- name: MaxRuntimeRestartCount :one
-- The highest restart count recorded for a container (0 for none). The catch-up
-- records a "missed" row only when Docker's count is higher.
SELECT coalesce(max(restart_count), 0)::integer AS max_count FROM app_runtime_events WHERE container_name = @container_name::text;

-- name: RuntimeEventSince :one
-- True when a crash was already recorded for the container at or after a time
-- (a stopped container is recorded once, not again at every hourly catch-up).
SELECT EXISTS (SELECT 1 FROM app_runtime_events WHERE container_name = @container_name::text AND occurred_at >= @since::timestamptz) AS recorded;

-- name: RuntimeGoneRecorded :one
-- True when a "container is gone" row (an exit with no exit code) exists for the
-- container: a missing container is recorded once.
SELECT EXISTS (SELECT 1 FROM app_runtime_events WHERE container_name = @container_name::text AND kind = 'exit' AND exit_code IS NULL) AS recorded;
