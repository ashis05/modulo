-- Deployments queries. A deployment runs one build's image.

-- name: InsertDeployment :one
-- Used by the agent after a build and by the panel's redeploy/promote (the
-- panel has its own Drizzle copy). image_ref, sha and message come from the build.
INSERT INTO deployments (app_id, build_id, trigger, image_ref, commit_sha, commit_message, requested_by)
VALUES (@app_id, @build_id, @trigger, @image_ref, @commit_sha, left(@commit_message::text, 200), @requested_by)
RETURNING id;

-- name: GetDeploymentWithApp :one
SELECT d.id AS deployment_id, d.build_id, d.trigger, d.status, d.image_ref, d.commit_sha, d.commit_message,
       d.container_name, d.container_id, d.github_deployment_id, d.requested_by,
       a.id AS app_id, a.slug AS app_slug, a.project_id, a.port, a.cpu_millis, a.memory_mb,
       a.health_path, a.health_timeout_seconds, a.read_only_rootfs, a.status AS app_status,
       a.current_deployment_id, a.production_branch,
       a.release_command, a.release_timeout_seconds, a.rollback_command,
       p.slug AS project_slug, p.subnet_index,
       r.repo_id, r.full_name,
       i.installation_id, i.suspended_at
FROM deployments d
JOIN apps a ON a.id = d.app_id
JOIN projects p ON p.id = a.project_id
JOIN github_repos r ON r.repo_id = a.repo_id
JOIN github_installations i ON i.installation_id = r.installation_id
WHERE d.id = $1;

-- name: StartDeployment :execrows
UPDATE deployments SET status = 'deploying', started_at = COALESCE(started_at, now())
WHERE id = $1 AND status IN ('queued', 'deploying');

-- name: SetDeploymentContainer :exec
UPDATE deployments SET container_name = @container_name, container_id = @container_id WHERE id = @id;

-- name: MarkDeploymentLive :exec
-- Run in one transaction with SupersedeLiveDeployments and SetAppCurrentDeployment.
UPDATE deployments SET status = 'live', live_at = now(), error = NULL WHERE id = $1;

-- name: SupersedeLiveDeployments :many
-- Marks the app's current live deployment (other than the new one) superseded.
-- Returns it so the caller can stop its container after the grace period.
UPDATE deployments SET status = 'superseded', finished_at = now()
WHERE app_id = @app_id AND status = 'live' AND id <> @keep_id
RETURNING id, container_name, container_id, github_deployment_id;

-- name: MarkDeploymentFailed :exec
UPDATE deployments SET status = 'failed', error = $2, finished_at = now()
WHERE id = $1 AND status IN ('queued', 'deploying');

-- name: CancelDeploymentIfActive :exec
UPDATE deployments SET status = 'cancelled', error = $2, finished_at = now()
WHERE id = $1 AND status IN ('queued', 'deploying');

-- name: ResetDeploymentToQueued :exec
-- A retried deploy job starts again from a clean slate.
UPDATE deployments SET status = 'queued', started_at = NULL, finished_at = NULL, error = NULL
WHERE id = $1 AND status IN ('queued', 'deploying');

-- name: SetAppCurrentDeployment :exec
UPDATE apps SET current_deployment_id = @deployment_id, updated_at = now() WHERE id = @app_id;

-- name: ClearAppCurrentDeployment :exec
UPDATE apps SET current_deployment_id = NULL, updated_at = now() WHERE id = $1;

-- name: SetDeploymentGithubID :exec
UPDATE deployments SET github_deployment_id = $2 WHERE id = $1;

-- name: ListDeploymentsForApp :many
SELECT id, build_id, trigger, status, image_ref, commit_sha, commit_message, error,
       requested_by, created_at, started_at, live_at, finished_at
FROM deployments WHERE app_id = $1 ORDER BY created_at DESC LIMIT @row_limit;

-- name: LatestSuccessfulDeploymentForApp :one
-- The most recent deployment that went live (live or since superseded).
SELECT id, build_id, image_ref, commit_sha, status, live_at
FROM deployments WHERE app_id = $1 AND live_at IS NOT NULL ORDER BY live_at DESC LIMIT 1;

-- name: CountInflightDeployments :one
-- Deployments queued or deploying, for the registry GC's exclusivity check.
SELECT count(*) FROM deployments WHERE status IN ('queued', 'deploying');

-- name: ListLiveDeployments :many
-- Everything reconcile needs to check against Docker and the route files.
SELECT d.id, d.app_id, d.container_name, d.container_id, d.image_ref,
       a.slug AS app_slug, a.port, a.project_id, p.slug AS project_slug, p.subnet_index
FROM deployments d
JOIN apps a ON a.id = d.app_id
JOIN projects p ON p.id = a.project_id
WHERE d.status = 'live';

-- name: InsertDeploymentLogLines :copyfrom
INSERT INTO deployment_log_lines (deployment_id, seq, ts, line) VALUES ($1, $2, $3, $4);

-- name: InsertDeploymentLogLine :exec
INSERT INTO deployment_log_lines (deployment_id, seq, ts, line)
VALUES ($1, COALESCE((SELECT max(seq) + 1 FROM deployment_log_lines WHERE deployment_id = $1), 0), now(), $2);

-- name: ListDeploymentLogLinesAfter :many
SELECT seq, ts, line FROM deployment_log_lines
WHERE deployment_id = @deployment_id AND seq > @after_seq ORDER BY seq LIMIT @row_limit;

-- name: DeleteDeploymentLogLines :exec
DELETE FROM deployment_log_lines WHERE deployment_id = $1;

-- name: DeleteOldDeploymentLogLines :execrows
-- One batch of at most 5,000 rows; the caller loops until zero rows.
DELETE FROM deployment_log_lines WHERE (deployment_id, seq) IN (
    SELECT deployment_id, seq FROM deployment_log_lines WHERE ts < @cutoff::timestamptz LIMIT 5000);

-- name: AssignProjectSubnet :one
-- Gives the project the lowest free subnet index, or returns its existing one.
-- Call inside a transaction that first takes SELECT pg_advisory_xact_lock(<const>),
-- so two deploys can't pick the same index. Returns no row if all 254 are taken.
UPDATE projects SET subnet_index = (
    SELECT g.n FROM generate_series(1, 254) AS g(n)
    WHERE NOT EXISTS (SELECT 1 FROM projects x WHERE x.subnet_index = g.n) LIMIT 1)
WHERE projects.id = @project_id AND projects.subnet_index IS NULL
RETURNING subnet_index;

-- name: GetProjectSubnet :one
SELECT subnet_index FROM projects WHERE id = $1;

-- name: ClearProjectSubnet :exec
UPDATE projects SET subnet_index = NULL WHERE id = $1;
