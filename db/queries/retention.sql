-- Image retention.

-- name: ListSuccessfulBuildsForApp :many
-- Newest first. The caller keeps the first N and prunes the rest.
SELECT id, image_ref, commit_sha, finished_at, image_pruned_at
FROM builds WHERE app_id = $1 AND status = 'succeeded' AND image_ref IS NOT NULL
ORDER BY created_at DESC;

-- name: MarkBuildImagePruned :exec
UPDATE builds SET image_pruned_at = now() WHERE id = $1;

-- name: ListProtectedImageRefs :many
-- Images that must not be pruned: anything live or deploying, and anything
-- deployed since @since (default: the last 24 hours).
SELECT DISTINCT image_ref FROM deployments
WHERE status IN ('queued', 'deploying', 'live')
   OR (live_at IS NOT NULL AND live_at > @since::timestamptz);
