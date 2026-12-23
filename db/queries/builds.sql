-- name: GetBuildWithApp :one
SELECT b.id AS build_id, b.commit_sha, b.commit_message, b.status, b.requested_by, b.trigger,
       b.cancel_requested_at,
       a.id AS app_id, a.slug AS app_slug, a.project_id, a.production_branch,
       a.root_dir, a.port, a.cpu_millis, a.memory_mb,
       p.slug AS project_slug,
       r.repo_id, r.full_name, r.default_branch,
       i.installation_id, i.suspended_at
FROM builds b
JOIN apps a ON a.id = b.app_id
JOIN projects p ON p.id = a.project_id
JOIN github_repos r ON r.repo_id = a.repo_id
JOIN github_installations i ON i.installation_id = r.installation_id
WHERE b.id = $1;

-- name: InsertBuild :one
INSERT INTO builds (app_id, commit_sha, commit_message, trigger, requested_by)
VALUES (@app_id, @commit_sha, left(@commit_message::text, 200), @trigger, @requested_by)
RETURNING id;

-- name: StartBuild :execrows
-- Zero rows: the build was stopped (or finished) before it could start.
UPDATE builds SET status = 'running', started_at = now()
WHERE id = $1 AND status = 'queued' AND cancel_requested_at IS NULL;

-- name: SetBuildSha :exec
UPDATE builds SET commit_sha = @commit_sha, commit_message = left(@commit_message::text, 200) WHERE id = @id;

-- name: LockBuildForFinish :one
-- The finish transaction takes the row lock first, so a stop request from the
-- panel and the finish are decided one after the other.
SELECT status, (cancel_requested_at IS NOT NULL)::boolean AS cancel_requested
FROM builds WHERE id = $1 FOR UPDATE;

-- name: BuildCancelRequested :one
SELECT (cancel_requested_at IS NOT NULL)::boolean AS cancel_requested FROM builds WHERE id = $1;

-- name: FinishBuild :exec
UPDATE builds SET status = $2, mode = $3, image_ref = $4, error = $5, finished_at = now()
WHERE id = $1 AND status IN ('queued', 'running');

-- name: InsertBuildLogLines :copyfrom
INSERT INTO build_log_lines (build_id, seq, ts, line) VALUES ($1, $2, $3, $4);

-- name: DeleteOldLogLines :execrows
-- One batch of at most 5,000 rows; the caller loops until zero rows.
DELETE FROM build_log_lines WHERE (build_id, seq) IN (
    SELECT build_id, seq FROM build_log_lines WHERE ts < @cutoff::timestamptz LIMIT 5000);

-- name: BuildExistsForSha :one
SELECT EXISTS (
    SELECT 1 FROM builds WHERE app_id = $1 AND commit_sha = $2 AND trigger = 'push');

-- name: ResetBuildToQueued :exec
-- A retried or re-queued build job starts again from a clean slate.
UPDATE builds SET status = 'queued', started_at = NULL, finished_at = NULL, error = NULL
WHERE id = $1 AND status IN ('queued', 'running') AND cancel_requested_at IS NULL;

-- name: DeleteBuildLogLines :exec
DELETE FROM build_log_lines WHERE build_id = $1;

-- name: FailBuildIfActive :exec
-- A build whose stop was requested ends as cancelled, not failed.
UPDATE builds SET
    status = CASE WHEN cancel_requested_at IS NULL THEN 'failed' ELSE 'cancelled' END,
    error = CASE WHEN cancel_requested_at IS NULL THEN $2 ELSE 'Build stopped' END,
    finished_at = now()
WHERE id = $1 AND status IN ('queued', 'running');

-- name: CancelBuildIfActive :exec
UPDATE builds SET status = 'cancelled', error = $2, finished_at = now()
WHERE id = $1 AND status IN ('queued', 'running');

-- name: InsertBuildLogLine :exec
INSERT INTO build_log_lines (build_id, seq, ts, line)
VALUES ($1, COALESCE((SELECT max(seq) + 1 FROM build_log_lines WHERE build_id = $1), 0), now(), $2);
