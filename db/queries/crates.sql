-- Crates. Related queries go in this file or in crates_*.sql files.

-- name: PurgeCrateBrowser :exec
-- The sweep: leftover inputs after 10 minutes, expired results, metadata after 30 days.
WITH a AS (UPDATE crate_requests SET sealed_input = NULL WHERE sealed_input IS NOT NULL AND created_at < now() - interval '10 minutes'),
     b AS (DELETE FROM crate_results WHERE expires_at < now())
DELETE FROM crate_requests WHERE created_at < now() - interval '30 days';

-- The crate manager (agent/internal/cratemgr). Every statement that changes a
-- row is guarded by what it expects to find, so a retry, a second agent or the panel
-- marking a crate 'deleting' never gets overwritten.

-- name: GetBucket :one
SELECT * FROM buckets WHERE id = $1;

-- name: ListBucketsForReconcile :many
SELECT * FROM buckets ORDER BY created_at, id;

-- name: CountReadyBuckets :one
SELECT count(*) FROM buckets WHERE status = 'ready';

-- name: GetPlatformBaseDomain :one
SELECT base_domain FROM platform_settings;

-- name: TransitionBucketStatus :execrows
-- Zero rows: somebody else changed the status first.
UPDATE buckets
SET status = @to_status::text, error = sqlc.narg('error')::text, updated_at = now()
WHERE id = @id AND status = ANY(@from_statuses::text[]);

-- name: SetBucketError :execrows
-- Writes the visible error text without touching the status (a crate stays ready).
UPDATE buckets SET error = sqlc.narg('error')::text, updated_at = now() WHERE id = @id;

-- name: SealBucketBrowseKey :one
-- Compare-and-set of the browse key: the sealed secret and the public ids, in one
-- statement, BEFORE the key exists in Garage. @expected is the garage_key_id the row
-- has now (NULL on the first seal); zero rows means another attempt got there first.
UPDATE buckets
SET sealed_browse_secret = @sealed_browse_secret, key_id = @key_id, garage_key_id = @garage_key_id, updated_at = now()
WHERE id = @id AND status IN ('creating', 'ready', 'error', 'deleting') AND garage_key_id IS NOT DISTINCT FROM sqlc.narg('expected')::text
RETURNING *;

-- name: SetBucketUsage :execrows
UPDATE buckets
SET bytes_used = @bytes_used, objects_used = @objects_used, unfinished_bytes = @unfinished_bytes,
    over_quota = @over_quota, usage_at = now()
WHERE id = @id AND status = 'ready';

-- name: DeleteBucketRow :execrows
-- Cascades to bucket_links. Only a crate that is being deleted.
DELETE FROM buckets WHERE id = @id AND status = 'deleting';

-- name: GetBucketLink :one
SELECT * FROM bucket_links WHERE id = $1;

-- name: ListBucketLinksForBucket :many
SELECT * FROM bucket_links WHERE bucket_id = $1 ORDER BY created_at, id;

-- name: ListBucketLinksForReconcile :many
SELECT * FROM bucket_links ORDER BY created_at, id;

-- name: SealBucketLinkKey :one
-- Compare-and-set of a link's key, before the key exists in Garage (first seal:
-- @expected is NULL; a heal after the key was lost for good replaces the old id).
UPDATE bucket_links
SET sealed_secret = @sealed_secret, key_id = @key_id, garage_key_id = @garage_key_id, updated_at = now()
WHERE id = @id AND status IN ('pending', 'ready', 'failed') AND garage_key_id IS NOT DISTINCT FROM sqlc.narg('expected')::text
RETURNING *;

-- name: RotateBucketLinkKey :one
-- Swaps a ready link to a new sealed key and parks the old key id for retirement.
-- Zero rows: the link changed (not ready, a retirement is still open, another rotation won).
UPDATE bucket_links
SET sealed_secret = @sealed_secret, key_id = @key_id, garage_key_id = @garage_key_id,
    retiring_key_id = @retiring_key_id, rotated_at = now(), updated_at = now()
WHERE id = @id AND status = 'ready' AND retiring_key_id IS NULL AND garage_key_id = @expected::text
RETURNING *;

-- name: TransitionBucketLinkStatus :execrows
UPDATE bucket_links
SET status = @to_status::text, updated_at = now()
WHERE id = @id AND status = ANY(@from_statuses::text[]);

-- name: DeleteBucketLinkRow :execrows
-- Only a link the panel or a job already marked for removal.
DELETE FROM bucket_links WHERE id = @id AND status IN ('revoking', 'failed', 'pending');

-- name: ClearBucketLinkRetiring :execrows
UPDATE bucket_links SET retiring_key_id = NULL WHERE id = @id AND retiring_key_id = @retiring_key_id;

-- name: ListRetiringBucketLinks :many
-- Links with an old key waiting to be deleted, with when the app's live deployment
-- went live (NULL when it has none): the old key can go once a deployment that
-- started after the rotation is live.
SELECT l.id, l.bucket_id, l.retiring_key_id, l.rotated_at, d.live_at AS live_at, d.started_at AS live_started_at
FROM bucket_links l
LEFT JOIN apps a ON a.id = l.app_id
LEFT JOIN deployments d ON d.id = a.current_deployment_id AND d.status = 'live'
WHERE l.retiring_key_id IS NOT NULL
ORDER BY l.rotated_at, l.id;

-- name: ListCrateRedeployTargets :many
-- The link's app, when it has a live deployment and no queued one (a retry of a
-- rotation must not queue a second redeploy). Same columns a redeploy copies.
SELECT a.id AS app_id, a.project_id, d.build_id, d.image_ref, d.commit_sha, d.commit_message
FROM bucket_links l
JOIN apps a ON a.id = l.app_id AND a.status = 'active'
JOIN deployments d ON d.id = a.current_deployment_id AND d.status = 'live'
WHERE l.id = $1
  AND NOT EXISTS (SELECT 1 FROM deployments q WHERE q.app_id = a.id AND q.status = 'queued');

-- name: ListBucketLinksForApp :many
-- What the deploy overlay needs for each of an app's links: the link, its sealed key
-- and the crate it points at.
SELECT l.id AS link_id, l.env_prefix, l.status AS link_status, l.garage_key_id, l.sealed_secret, l.key_id,
       b.id AS bucket_id, b.slug, b.status AS bucket_status, b.s3_name, b.error AS bucket_error
FROM bucket_links l
JOIN buckets b ON b.id = l.bucket_id
WHERE l.app_id = $1
ORDER BY l.env_prefix, l.id;
