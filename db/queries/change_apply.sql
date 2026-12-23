-- Applying change requests (agent/internal/changeapply). The panel
-- moves a request from pending to applying; only these queries move it on.

-- name: GetChangeRequest :one
SELECT * FROM change_requests WHERE id = $1;

-- name: LockChangeRequest :one
-- Inside the apply transaction: no second job can decide the same request.
SELECT * FROM change_requests WHERE id = $1 FOR UPDATE;

-- name: FinishChangeRequest :execrows
-- applying -> applied. Zero rows: it was no longer applying.
UPDATE change_requests SET status = 'applied', error = NULL, updated_at = now()
WHERE id = $1 AND status = 'applying';

-- name: FailChangeRequest :execrows
-- applying -> failed with a short, safe reason. Zero rows: it was no longer applying.
UPDATE change_requests SET status = 'failed', error = left(@error::text, 500), updated_at = now()
WHERE id = @id AND status = 'applying';

-- name: FailChangeRequestForJob :execrows
-- The queue gave up on a change_apply job (refused, permanent error, out of
-- attempts, heartbeat lost). The request must not stay "applying" forever, but
-- a job that is not the approver's must not kill the real one: the request
-- fails only when no other change_apply job for it is still queued or running.
UPDATE change_requests cr SET status = 'failed', error = left(@error::text, 500), updated_at = now()
WHERE cr.id = @id AND cr.status = 'applying'
  AND NOT EXISTS (
      SELECT 1 FROM jobs j
      WHERE j.type = 'change_apply' AND j.status IN ('queued', 'running')
        AND j.id <> @job_id AND j.payload->>'request_id' = cr.id::text);

-- name: ReturnChangeRequestToPending :execrows
-- The plan changed between approval and apply: back to pending with the new plan
-- and hash, the decision cleared, and the reason in error.
UPDATE change_requests SET status = 'pending', plan = @plan::jsonb, plan_hash = @plan_hash,
    decided_by = NULL, decided_at = NULL, decision_input = '{}'::jsonb,
    error = left(@error::text, 500), updated_at = now()
WHERE id = @id AND status = 'applying';

-- name: SupersedeApplyingRequest :execrows
-- A newer push request is already pending for this repo and branch: this one is
-- replaced instead of returning to pending.
UPDATE change_requests SET status = 'superseded', error = left(@error::text, 500), updated_at = now()
WHERE id = @id AND status = 'applying';

-- name: LockAppForChange :one
-- FOR SHARE: a delete that starts meanwhile waits for this transaction, and
-- one that already started shows as status deleting.
SELECT id, project_id, slug, status, current_deployment_id FROM apps WHERE id = $1 FOR SHARE;

-- name: GetDeploymentForChange :one
-- The deployment a redeploy or rollback runs again, with what decides whether
-- it still can.
SELECT d.id, d.app_id, d.build_id, d.status, d.image_ref, d.commit_sha, d.commit_message,
       d.live_at, b.image_pruned_at
FROM deployments d
JOIN builds b ON b.id = d.build_id
WHERE d.id = $1 AND d.app_id = $2;

-- name: InsertBuildForChange :one
INSERT INTO builds (app_id, commit_sha, commit_message, trigger, requested_by, change_request_id)
VALUES (@app_id, @commit_sha, left(@commit_message::text, 200), @trigger, @requested_by, @change_request_id)
RETURNING id;

-- name: InsertDeploymentForChange :one
INSERT INTO deployments (app_id, build_id, trigger, image_ref, commit_sha, commit_message, requested_by, change_request_id)
VALUES (@app_id, @build_id, @trigger, @image_ref, @commit_sha, left(@commit_message::text, 200), @requested_by, @change_request_id)
RETURNING id;

-- Applying a push request. Every statement runs inside the apply
-- transaction, under the project lock.

-- name: GetConfigSourceForRepo :one
SELECT * FROM config_sources WHERE project_id = $1 AND repo_id = $2;

-- name: NewerPushRequestExists :one
-- Another push request for the same repo and branch, created later, that has
-- been applied or is being applied: this one is out of date and must not run
-- over it.
SELECT EXISTS (
    SELECT 1 FROM change_requests o, change_requests me
    WHERE me.id = @id AND o.id <> me.id AND o.project_id = me.project_id AND o.kind = 'push'
      AND o.repo_id = me.repo_id AND o.branch = me.branch
      AND o.status IN ('applying', 'applied')
      AND (o.created_at, o.id) > (me.created_at, me.id)
);

-- name: PendingPushExists :one
SELECT EXISTS (
    SELECT 1 FROM change_requests o, change_requests me
    WHERE me.id = @id AND o.id <> me.id AND o.project_id = me.project_id AND o.kind = 'push'
      AND o.repo_id = me.repo_id AND o.branch = me.branch AND o.status = 'pending'
);

-- name: SetChangeRequestPlan :execrows
-- An admin's own push saw no plan: the plan recomputed under the lock replaces
-- the one recorded when it was queued, so the record shows what was applied.
UPDATE change_requests SET plan = @plan::jsonb, plan_hash = @plan_hash, updated_at = now()
WHERE id = @id AND status = 'applying';

-- name: GetConfigAppBySlug :one
SELECT id, project_id, slug, status, repo_id, production_branch, config_source_id
FROM apps WHERE project_id = $1 AND slug = $2;

-- name: InsertConfigApp :one
INSERT INTO apps (project_id, slug, name, repo_id, production_branch, root_dir, port, cpu_millis, memory_mb,
                  health_path, health_timeout_seconds, read_only_rootfs, created_by, config_source_id, managed_fields)
VALUES (@project_id, @slug, @slug, @repo_id, @production_branch, @root_dir, @port, @cpu_millis, @memory_mb,
        sqlc.narg('health_path'), @health_timeout_seconds, @read_only_rootfs, @created_by, @config_source_id, @managed_fields::text[])
RETURNING id;

-- name: UpdateConfigApp :execrows
-- Adopt (expect_source null) or update (expect_source = the source) one app of
-- this repo and branch. A null value leaves that column as it is, so only the
-- keys the file wrote change. managed_fields becomes exactly the written keys.
UPDATE apps SET
    root_dir = COALESCE(sqlc.narg('root_dir'), root_dir),
    port = COALESCE(sqlc.narg('port')::int, port),
    cpu_millis = COALESCE(sqlc.narg('cpu_millis')::int, cpu_millis),
    memory_mb = COALESCE(sqlc.narg('memory_mb')::int, memory_mb),
    health_path = COALESCE(sqlc.narg('health_path'), health_path),
    health_timeout_seconds = COALESCE(sqlc.narg('health_timeout_seconds')::int, health_timeout_seconds),
    read_only_rootfs = COALESCE(sqlc.narg('read_only_rootfs')::bool, read_only_rootfs),
    config_source_id = @config_source_id, managed_fields = @managed_fields::text[], updated_at = now()
WHERE id = @id AND project_id = @project_id AND repo_id = @repo_id AND production_branch = @production_branch
  AND status = 'active' AND config_source_id IS NOT DISTINCT FROM sqlc.narg('expect_source')::uuid;

-- name: ReleaseConfigApp :execrows
-- keep: the app stays, editable again (a trigger clears managed_fields).
UPDATE apps SET config_source_id = NULL, updated_at = now()
WHERE id = @id AND project_id = @project_id AND config_source_id = @config_source_id;

-- name: ReleaseConfigLinksForApp :execrows
UPDATE database_links SET config_source_id = NULL
WHERE app_id = @app_id AND project_id = @project_id AND config_source_id = @config_source_id;

-- name: ReleaseConfigLink :execrows
UPDATE database_links SET config_source_id = NULL
WHERE app_id = @app_id AND database_id = @database_id AND project_id = @project_id AND config_source_id = @config_source_id;

-- name: MarkConfigAppDeleting :execrows
-- Only an active app this source owns.
UPDATE apps SET status = 'deleting', updated_at = now()
WHERE id = @id AND project_id = @project_id AND status = 'active' AND config_source_id = @config_source_id;

-- name: InsertConfigLink :one
INSERT INTO database_links (database_id, app_id, project_id, env_key, created_by, config_source_id)
VALUES (@database_id, @app_id, @project_id, @env_key, @created_by, @config_source_id)
RETURNING id;

-- name: NewerLiveDeploymentExists :one
-- Did a deployment of this app go live after the given time (a build request's
-- creation)? live_at is set when a deployment goes live and never cleared, so a
-- deployment since superseded still counts. Rollbacks count too.
SELECT EXISTS (
    SELECT 1 FROM deployments WHERE app_id = @app_id AND live_at > @since::timestamptz
);
