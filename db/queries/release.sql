-- The release command, rollbacks and snapshots. Every query of the feature
-- lives in this file.

-- name: PlanListAppRelease :many
-- The release settings of every app of the project on one repo and
-- branch, for the config planner. Commands are the user's own text (not secrets).
SELECT slug, release_command, release_timeout_seconds, rollback_command
FROM apps
WHERE project_id = @project_id AND repo_id = @repo_id AND production_branch = @branch
ORDER BY slug;

-- name: ApplyConfigAppRelease :execrows
-- Write the release keys a modulo.yml wrote (app_create, app_adopt,
-- app_update). A null value leaves that column as it is, so only written keys
-- change. managed_fields is set by UpdateConfigApp / InsertConfigApp, not here.
UPDATE apps SET
    release_command = COALESCE(sqlc.narg('release_command')::text, release_command),
    release_timeout_seconds = COALESCE(sqlc.narg('release_timeout_seconds')::int, release_timeout_seconds),
    rollback_command = COALESCE(sqlc.narg('rollback_command')::text, rollback_command),
    updated_at = now()
WHERE id = @id AND project_id = @project_id;

-- Pre-release and pre-restore snapshots (agent/internal/snapshot). Files are
-- ciphertext named by file_name; the row is the truth, the sweeper reconciles.

-- name: InsertSnapshotWriting :one
-- The row exists before the first byte is written, so a file always has a row.
INSERT INTO release_snapshots (database_id, app_id, project_id, release_run_id, kind, status, file_name)
VALUES (@database_id, @app_id, @project_id, sqlc.narg('release_run_id')::uuid, @kind, 'writing', @file_name)
RETURNING id, created_at;

-- name: GetSnapshot :one
SELECT id, database_id, app_id, project_id, release_run_id, kind, status, bytes, plain_bytes,
       sha256, key_id, pg_major, file_name, created_at, pruned_at
FROM release_snapshots WHERE id = @id;

-- name: MarkSnapshotReady :execrows
-- The CHECK needs all of these at once. The keep-three trigger runs here, so the
-- caller prunes first.
UPDATE release_snapshots
SET status = 'ready', bytes = @bytes, plain_bytes = @plain_bytes, sha256 = @sha256,
    key_id = @key_id, pg_major = @pg_major
WHERE id = @id AND status = 'writing';

-- name: MarkSnapshotNotTaken :execrows
-- failed or skipped_too_large; the file name is cleared (the file is gone).
UPDATE release_snapshots
SET status = @status, file_name = NULL
WHERE id = @id AND status = 'writing' AND @status::text IN ('failed', 'skipped_too_large');

-- name: ListReadySnapshotsForDatabase :many
-- Newest first. Used to keep the last three of a kind.
SELECT id, file_name, bytes, created_at
FROM release_snapshots
WHERE database_id = @database_id AND kind = @kind AND status = 'ready'
ORDER BY created_at DESC, id DESC;

-- name: MarkSnapshotPruned :one
-- Returns the file to delete. Only a ready row can be pruned.
UPDATE release_snapshots
SET status = 'pruned', pruned_at = now()
WHERE id = @id AND status = 'ready'
RETURNING file_name;

-- name: SumReadySnapshotBytes :one
SELECT COALESCE(SUM(bytes), 0)::bigint FROM release_snapshots WHERE status = 'ready';

-- name: OldestPrunableSnapshot :one
-- The oldest ready snapshot of any database that has more than one ready snapshot
-- of its kind (the budget makes room by pruning these).
SELECT s.id, s.file_name
FROM release_snapshots s
WHERE s.status = 'ready'
  AND (SELECT count(*) FROM release_snapshots o
        WHERE o.database_id = s.database_id AND o.kind = s.kind AND o.status = 'ready') > 1
ORDER BY s.created_at ASC, s.id ASC
LIMIT 1;

-- name: ListSnapshotFileRefs :many
-- Every file a row still claims: writing or ready. A file not in this list has no row.
SELECT id, file_name, status FROM release_snapshots
WHERE status IN ('writing', 'ready') AND file_name IS NOT NULL;

-- name: FailStaleWritingSnapshots :execrows
-- A snapshot still writing after an hour belongs to a dead process.
UPDATE release_snapshots
SET status = 'failed', file_name = NULL
WHERE status = 'writing' AND created_at < now() - make_interval(secs => @older_than_seconds::float8);

-- name: FailAllWritingSnapshots :execrows
-- Agent start: nothing is running yet, so every writing row is dead.
UPDATE release_snapshots SET status = 'failed', file_name = NULL WHERE status = 'writing';

-- name: PruneSnapshotsWithoutFile :execrows
-- Rows whose file is gone: marked pruned (called per id after a stat).
UPDATE release_snapshots SET status = 'pruned', pruned_at = now()
WHERE id = ANY(@ids::uuid[]) AND status = 'ready';

-- name: ListSnapshotFilesForDatabase :many
SELECT file_name FROM release_snapshots
WHERE database_id = @database_id AND file_name IS NOT NULL;

-- name: ListSnapshotFilesForApp :many
SELECT file_name FROM release_snapshots
WHERE app_id = @app_id AND file_name IS NOT NULL;

-- name: ListSnapshotGroupsOverKept :many
-- Databases and kinds with more ready snapshots than the agent keeps. The
-- keep-three trigger makes this empty; the sweeper checks as a safety net.
SELECT database_id, kind FROM release_snapshots
WHERE status = 'ready'
GROUP BY database_id, kind
HAVING count(*) > @kept::int;

-- name: MigrationsAppLinked :one
-- The migrations_read handler's check that the app named in the sealed request
-- is linked to the database it will read, in the request's project.
SELECT EXISTS (
    SELECT 1 FROM database_links
    WHERE app_id = @app_id AND database_id = @database_id AND project_id = @project_id
) AS linked;

-- name: InsertReleaseRunRunning :one
-- The row of a release command that is starting. log_from_seq is the
-- deployment log's next sequence number, so the run's output is that range.
INSERT INTO release_runs (app_id, project_id, kind, deployment_id, status, command, commit_sha,
                          requested_by, log_from_seq, started_at)
VALUES (@app_id, @project_id, 'release', @deployment_id, 'running', @command, sqlc.narg('commit_sha'),
        sqlc.narg('requested_by'), @log_from_seq, now())
RETURNING id;

-- name: FinishReleaseRun :execrows
-- Close a running release row. A row that is no longer running is left.
UPDATE release_runs SET
    status = @status,
    exit_code = sqlc.narg('exit_code'),
    error_code = sqlc.narg('error_code'),
    log_to_seq = sqlc.narg('log_to_seq'),
    finished_at = now()
WHERE id = @id AND status = 'running';

-- name: FailRunningReleaseRuns :execrows
-- Startup recovery. Nothing is running yet, so a release row still
-- 'running' belongs to a dead process. Only kind 'release': the two actions
-- are recovered by their own package.
UPDATE release_runs SET status = 'failed', error_code = 'interrupted', finished_at = now()
WHERE kind = 'release' AND status = 'running';

-- name: DeleteOldReleaseRuns :execrows
-- One batch of at most 5,000 finished runs older than @cutoff, never
-- touching the newest @keep runs of each app. The caller loops until fewer rows.
DELETE FROM release_runs WHERE id IN (
    SELECT id FROM (
        SELECT id, created_at, status,
               row_number() OVER (PARTITION BY app_id ORDER BY created_at DESC, id DESC) AS rn
        FROM release_runs
    ) ranked
    WHERE rn > @keep::int AND created_at < @cutoff::timestamptz AND status NOT IN ('queued', 'running')
    LIMIT 5000);

-- name: DeleteOldReleaseLogLines :execrows
-- One batch of at most 5,000 lines of rollback and restore runs.
DELETE FROM release_log_lines WHERE (run_id, seq) IN (
    SELECT run_id, seq FROM release_log_lines WHERE ts < @cutoff::timestamptz LIMIT 5000);

-- The two rollback actions (agent/internal/releasectl). A release_runs row of
-- kind rollback_command or restore is inserted by the panel (an admin's click) or
-- by the change_apply job (an approved member request), status queued.

-- name: GetReleaseRun :one
SELECT id, app_id, project_id, kind, deployment_id, status, command, commit_sha, exit_code, error_code,
       requested_by, change_request_id, snapshot_id, log_from_seq, log_to_seq, started_at, finished_at, created_at, apps_stopped
FROM release_runs WHERE id = @id;

-- name: ClaimReleaseAction :execrows
-- The compare-and-set that makes a replayed job run once: only a queued action
-- becomes running.
UPDATE release_runs SET status = 'running', started_at = now()
WHERE id = @id AND kind <> 'release' AND status = 'queued';

-- name: FailQueuedReleaseAction :execrows
-- A job that was refused or never got to run frees the one-action-per-app slot. It
-- only touches a row that is the job's own: same project, same requester.
UPDATE release_runs SET status = 'failed', error_code = @error_code, finished_at = now()
WHERE id = @id AND project_id = @project_id AND requested_by = @requested_by
  AND kind <> 'release' AND status = 'queued';

-- name: FailRunningReleaseActions :many
-- Startup recovery: nothing is running yet, so an action still running belongs to a
-- dead process. Returns what the caller needs to undo a restore.
UPDATE release_runs SET status = 'failed', error_code = 'interrupted', finished_at = now()
WHERE kind <> 'release' AND status = 'running'
RETURNING id, app_id, project_id, kind, snapshot_id, apps_stopped;

-- name: ActiveDeploymentExistsForApp :one
-- A deploy of the app that is queued or running: a rollback or restore must wait.
SELECT EXISTS (SELECT 1 FROM deployments WHERE app_id = @app_id AND status IN ('queued', 'deploying')) AS active;

-- name: GetAppRelease :one
-- What an action needs of an app: the live deployment and the rollback command.
SELECT id, project_id, slug, status, current_deployment_id, rollback_command
FROM apps WHERE id = @id;

-- name: ListAppsLinkedToDatabase :many
-- Every app linked to a database, the named one first, then by id (the order the
-- deploy locks are taken in). container_name is the live deployment's, if any.
SELECT a.id, a.slug, a.project_id, a.status, a.current_deployment_id, dep.container_name
FROM database_links l
JOIN apps a ON a.id = l.app_id
LEFT JOIN deployments dep ON dep.id = a.current_deployment_id
WHERE l.database_id = @database_id
GROUP BY a.id, dep.container_name
ORDER BY (a.id = @first_app::uuid) DESC, a.id;

-- name: InsertReleaseLogLines :copyfrom
INSERT INTO release_log_lines (run_id, seq, ts, line) VALUES ($1, $2, $3, $4);

-- name: InsertReleaseActionRun :one
-- Used by change_apply for an approved release_rollback / release_restore request:
-- the queued row the job will claim. requested_by is the approver.
INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by, change_request_id, snapshot_id)
VALUES (@app_id, @project_id, @kind, 'queued', sqlc.narg('command'), @requested_by, @change_request_id, sqlc.narg('snapshot_id'))
RETURNING id;

-- name: ListLinkedPostgresForApp :many
-- Ids of an app's linked databases, for recovery.
SELECT d.id FROM database_links l JOIN databases d ON d.id = l.database_id
WHERE l.app_id = @app_id AND d.kind = 'postgres';

-- name: ReleaseActionActiveForApp :one
-- A rollback command or restore of the app that is queued or running: the unique
-- index would refuse a second, so change_apply asks first (an error would abort its
-- transaction).
SELECT EXISTS (SELECT 1 FROM release_runs WHERE app_id = @app_id AND kind <> 'release' AND status IN ('queued', 'running')) AS active;

-- name: AppendRestoreStopped :exec
-- A restore records an app BEFORE it stops it, so a stop that fails half way is
-- still started again, and recovery starts only these apps.
UPDATE release_runs SET apps_stopped = array_append(apps_stopped, @app_id::uuid)
WHERE id = @id AND NOT (@app_id::uuid = ANY (apps_stopped));

-- name: GetAppLiveContainer :one
-- The container of an app's current deployment, if it has one.
SELECT dep.container_name
FROM apps a
LEFT JOIN deployments dep ON dep.id = a.current_deployment_id
WHERE a.id = @id;

-- name: FailQueuedReleaseActionNoRequester :execrows
-- A queued action whose requester was deleted (requested_by
-- SET NULL) can never be claimed, because the handler needs the requester. The
-- job's own run id and project scope it; a row with a live requester is never touched.
UPDATE release_runs SET status = 'failed', error_code = @error_code, finished_at = now()
WHERE id = @id AND project_id = @project_id AND requested_by IS NULL
  AND kind <> 'release' AND status = 'queued';

-- name: FailStaleQueuedReleaseActions :execrows
-- A queued rollback or restore older than @older_than_seconds with no queued or
-- running job holds the app's one-action slot forever: fail it as interrupted.
UPDATE release_runs r SET status = 'failed', error_code = 'interrupted', finished_at = now()
WHERE r.kind <> 'release' AND r.status = 'queued'
  AND r.created_at < now() - make_interval(secs => @older_than_seconds::float8)
  AND NOT EXISTS (
    SELECT 1 FROM jobs j
    WHERE j.type IN ('release_rollback', 'release_restore')
      AND j.status IN ('queued', 'running')
      AND j.payload ->> 'run_id' = r.id::text);

-- name: OldestPrunableSnapshotForRoom :one
-- The oldest ready snapshot that may be pruned to make room
-- (it is one of a database that keeps more than one of its kind). @same_project
-- limits it to the project taking the snapshot, otherwise it takes any other
-- project's; pre_restore safety copies are only eligible when @allow_restore.
SELECT s.id, s.file_name
FROM release_snapshots s
WHERE s.status = 'ready'
  AND ((@same_project::bool AND s.project_id = @project_id::uuid)
       OR (NOT @same_project::bool AND s.project_id <> @project_id::uuid))
  AND (@allow_restore::bool OR s.kind <> 'pre_restore')
  AND (SELECT count(*) FROM release_snapshots o
        WHERE o.database_id = s.database_id AND o.kind = s.kind AND o.status = 'ready') > 1
ORDER BY s.created_at ASC, s.id ASC
LIMIT 1;
