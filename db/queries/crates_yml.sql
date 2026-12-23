-- Crates declared in modulo.yml (agent/internal/configplan, changeapply).
-- Names, numbers and statuses only: no key, no sealed column.

-- name: PlanListBuckets :many
SELECT slug, status, quota_mb, created_via FROM buckets WHERE project_id = $1 ORDER BY slug;

-- name: PlanListBucketLinks :many
SELECT a.slug AS app_slug, b.slug AS bucket_slug, l.env_prefix
FROM bucket_links l
JOIN apps a ON a.id = l.app_id
JOIN buckets b ON b.id = l.bucket_id
WHERE l.project_id = $1
ORDER BY a.slug, b.slug, l.env_prefix;

-- name: PlanBucketTotals :one
-- The counts and budget the buckets_limits trigger checks. Every status counts.
SELECT
    count(*) FILTER (WHERE buckets.project_id = @project_id)::bigint AS project_count,
    count(*)::bigint AS platform_count,
    coalesce(sum(quota_mb), 0)::bigint AS quota_mb,
    (SELECT count(*) FROM bucket_links bl WHERE bl.project_id = @project_id)::bigint AS link_count
FROM buckets;

-- name: CountYmlBucketsSince :one
-- modulo.yml creations by one project in a window (the 4 per day cap).
SELECT count(*) FROM buckets
WHERE project_id = @project_id AND created_via = 'modulo_yml' AND created_at > @since::timestamptz;

-- name: InsertConfigBucket :one
-- A crate made from a modulo.yml. max_objects is left to the agent's create job.
INSERT INTO buckets (project_id, slug, quota_mb, created_via, source_app_id, created_by)
VALUES (@project_id, @slug, @quota_mb, 'modulo_yml', sqlc.narg('source_app_id')::uuid, sqlc.narg('created_by')::uuid)
RETURNING id;

-- name: GetBucketBySlug :one
SELECT id, status, quota_mb FROM buckets WHERE project_id = @project_id AND slug = @slug;

-- name: InsertConfigBucketLink :one
INSERT INTO bucket_links (bucket_id, app_id, project_id, env_prefix, created_by)
VALUES (@bucket_id, @app_id, @project_id, @env_prefix, sqlc.narg('created_by')::uuid)
RETURNING id;

-- name: InsertJobForBucketIfNone :one
-- Queue a crate job keyed by its payload unless one with the same type and payload is
-- already waiting or running.
INSERT INTO jobs (type, payload, project_id, requested_by)
SELECT @type::text, @payload::jsonb, sqlc.narg('project_id')::uuid, sqlc.narg('requested_by')::uuid
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text AND payload = @payload::jsonb AND status IN ('queued', 'running')
)
RETURNING id;
