-- Shared database queries. More specific ones live in their own
-- db/queries/databases_<area>.sql; never hand-merge generated code.
-- Nothing here returns a sealed_* column to the panel; the panel selects
-- explicit columns. The agent reads the whole row.

-- name: CreateDatabase :one
INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb, created_via, source_app_id, created_by)
VALUES (@project_id, @slug, @kind, @version, @memory_mb, @cpu_millis, @disk_quota_mb, @created_via, sqlc.narg('source_app_id'), sqlc.narg('created_by'))
RETURNING *;

-- name: GetDatabase :one
SELECT * FROM databases WHERE id = $1;

-- name: GetDatabaseBySlug :one
SELECT * FROM databases WHERE project_id = $1 AND slug = $2;

-- name: ListDatabasesForProject :many
SELECT * FROM databases WHERE project_id = $1 ORDER BY created_at, id;

-- name: ListDatabasesForReconcile :many
-- What reconcile looks after: running databases and failed ones it may retry.
SELECT * FROM databases WHERE status IN ('ready', 'error') ORDER BY created_at, id;

-- name: ListOpenDatabases :many
-- Rows with unfinished work: what reconcile re-queues a job for.
SELECT * FROM databases WHERE status IN ('creating', 'restarting', 'deleting', 'renaming') ORDER BY created_at, id;

-- name: SetDatabaseStatus :execrows
UPDATE databases
SET status = @status::text, error = sqlc.narg('error')::text, updated_at = now()
WHERE id = @id;

-- name: CompareAndSetDatabaseSecrets :one
-- Stores the sealed passwords and the pinned image in ONE statement, before any
-- container exists. Zero rows means another attempt won: reload the row.
UPDATE databases SET
    sealed_password = @sealed_password, sealed_ro_password = @sealed_ro_password,
    sealed_rw_password = @sealed_rw_password, sealed_admin_password = sqlc.narg('sealed_admin_password'),
    key_id = @key_id, image_ref = @image_ref, updated_at = now()
WHERE id = @id AND sealed_password IS NULL
RETURNING *;

-- name: SetDatabaseHealth :execrows
UPDATE databases SET health = @health::text, health_at = now() WHERE id = @id;

-- name: SetDatabaseUsage :execrows
UPDATE databases SET
    volume_bytes = @volume_bytes, volume_at = now(),
    over_quota = @over_quota, read_only_guard = @read_only_guard
WHERE id = @id;

-- name: DeleteDatabase :execrows
DELETE FROM databases WHERE id = $1;

-- name: CountYmlDatabasesSince :one
-- modulo.yml creations by one project in a window (the 4 per day cap).
SELECT count(*) FROM databases
WHERE project_id = @project_id AND created_via = 'modulo_yml' AND created_at > @since::timestamptz;

-- name: InsertDatabaseLink :one
INSERT INTO database_links (database_id, app_id, project_id, env_key, created_by)
VALUES (@database_id, @app_id, @project_id, @env_key, sqlc.narg('created_by'))
RETURNING *;

-- name: DeleteDatabaseLink :execrows
DELETE FROM database_links WHERE id = @id AND project_id = @project_id;

-- name: ListLinksForDatabase :many
SELECT * FROM database_links WHERE database_id = $1 ORDER BY created_at, id;

-- name: ListLinksForApp :many
-- An app's links joined to their databases (the deploy overlay and the env list).
SELECT l.id AS link_id, l.env_key, l.updated_at AS link_updated_at, d.*
FROM database_links l JOIN databases d ON d.id = l.database_id
WHERE l.app_id = $1
ORDER BY l.created_at, l.id;

-- name: InsertJobForDatabaseIfNone :one
-- Queue a job keyed by its payload unless one with the same type and payload
-- is already waiting or running. One statement, so two callers cannot double-insert.
INSERT INTO jobs (type, payload, project_id, requested_by)
SELECT @type::text, @payload::jsonb, sqlc.narg('project_id')::uuid, sqlc.narg('requested_by')::uuid
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text AND payload = @payload::jsonb AND status IN ('queued', 'running')
)
RETURNING id;

-- What the config planner reads (agent/internal/configplan).

-- name: PlanListDatabases :many
SELECT slug, kind, version, status FROM databases WHERE project_id = $1 ORDER BY slug;

-- name: PlanDatabaseTotals :one
-- The counts and budgets the databases_limits trigger checks, in one row. Every
-- status counts, as in the trigger.
SELECT
    count(*) FILTER (WHERE project_id = @project_id)::bigint AS project_count,
    count(*)::bigint AS platform_count,
    coalesce(sum(disk_quota_mb), 0)::bigint AS disk_mb,
    coalesce(sum(memory_mb), 0)::bigint AS memory_mb
FROM databases;
