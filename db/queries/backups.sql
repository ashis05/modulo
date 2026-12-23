-- Agent-side backup queries. Fixed error codes only; no key, credential,
-- SQL or dump byte is read or written here except the sealed blobs, which the
-- agent alone opens.

-- name: GetBackupTarget :one
-- The sealed credentials are selected here and nowhere in the panel.
SELECT project_id, endpoint, bucket, region, prefix, sealed_credentials, key_id,
       age_recipient, recipient_fingerprint, include_redis, enabled, config_rev,
       tested_at, test_ok, test_error_code
FROM project_backup_targets
WHERE project_id = $1;

-- name: SetBackupTestResult :execrows
-- Stores a test result only for the settings revision it ran against. Zero rows
-- means the target changed or was removed while the test ran: the result is dropped.
UPDATE project_backup_targets
SET tested_at = now(), test_ok = $3, test_error_code = sqlc.narg(test_error_code)
WHERE project_id = $1 AND config_rev = $2;

-- name: InsertBackup :one
INSERT INTO backups (project_id, database_id, database_slug, database_kind, engine_version, kind, requested_by)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.narg(requested_by))
RETURNING *;

-- name: GetBackup :one
SELECT * FROM backups WHERE id = $1;

-- name: StartBackup :one
-- queued -> running. No row means it was already started or is gone.
UPDATE backups SET status = 'running', started_at = now()
WHERE id = $1 AND status = 'queued'
RETURNING *;

-- name: FinishBackupDone :execrows
UPDATE backups
SET status = 'done', object_key = $2, size_bytes = $3, sha256 = $4,
    recipient_fingerprint = $5, finished_at = now(), error_code = NULL
WHERE id = $1 AND status = 'running';

-- name: FinishBackupFailed :execrows
UPDATE backups
SET status = 'failed', error_code = $2, finished_at = now()
WHERE id = $1 AND status IN ('queued', 'running');

-- name: ListPrunableBackups :many
-- Finished backups of one database and kind, newest first. The caller keeps the
-- first N and prunes the rest. Only rows with an object are ever deleted by key.
SELECT id, project_id, object_key, created_at
FROM backups
WHERE database_id = $1 AND kind = $2 AND status = 'done'
ORDER BY created_at DESC, id DESC;

-- name: MarkBackupPruned :execrows
UPDATE backups SET status = 'pruned', pruned_at = now(), error_code = NULL
WHERE id = $1 AND status = 'done';

-- name: SetBackupPruneFailed :execrows
UPDATE backups SET error_code = 'prune_failed' WHERE id = $1 AND status = 'done';

-- name: ClaimRestoreRequest :one
-- queued -> running, and the sealed private key is handed to the agent exactly
-- once: it is nulled in the same statement that returns it.
UPDATE restore_requests AS r
SET status = 'running', started_at = now(), sealed_input = NULL
FROM restore_requests AS old
WHERE r.id = $1 AND old.id = r.id AND r.status = 'queued'
RETURNING r.id, r.project_id, r.backup_id, r.target, r.target_database_id, r.user_id,
          old.sealed_input AS sealed_input, r.key_id;

-- name: FinishRestoreRequest :execrows
UPDATE restore_requests
SET status = $2, error_code = sqlc.narg(error_code), finished_at = now(), sealed_input = NULL
WHERE id = $1 AND status IN ('queued', 'running');

-- name: SweepRestoreInputs :execrows
-- A key that was never opened (the agent was down) does not wait around.
UPDATE restore_requests SET sealed_input = NULL
WHERE sealed_input IS NOT NULL AND created_at < now() - interval '10 minutes';

-- name: ListBackupCandidates :many
-- Databases the project schedule may back up: ready, and the project's target is
-- enabled and its last test passed. Redis only when the project asked for it.
SELECT d.id, d.project_id, d.slug, d.kind, d.version
FROM databases d
JOIN project_backup_targets t ON t.project_id = d.project_id
WHERE d.status = 'ready' AND t.enabled AND t.test_ok IS TRUE
  AND (d.kind = 'postgres' OR (d.kind = 'redis' AND t.include_redis))
ORDER BY d.id;

-- name: ListScheduledBackupsSince :many
-- The scheduled (daily or weekly) attempts that matter for "is a backup due":
-- anything open, and anything that finished at or after @since.
SELECT status, finished_at
FROM backups
WHERE database_id = @database_id AND kind IN ('daily', 'weekly')
  AND (status IN ('queued', 'running') OR finished_at >= @since::timestamptz);

-- name: DeleteOldFailedBackups :execrows
-- Failed rows older than 30 days leave the table; done and pruned rows never do.
DELETE FROM backups
WHERE database_id = $1 AND status = 'failed' AND finished_at < now() - interval '30 days';

-- name: GetOpenBackupForDatabase :one
-- The queued or running backup of a database (there is at most one).
SELECT * FROM backups
WHERE database_id = $1 AND status IN ('queued', 'running')
ORDER BY created_at DESC LIMIT 1;

-- name: GetRecentFinalBackup :one
-- A final backup that finished lately: a delete that is retried after the
-- backup (a later step failed) reuses it instead of dumping again.
SELECT * FROM backups
WHERE database_id = $1 AND kind = 'final' AND status = 'done'
  AND finished_at > now() - interval '24 hours'
ORDER BY finished_at DESC LIMIT 1;

-- name: MoveBackupTargetPrefix :execrows
-- backup_prefix_move: the target's prefix, only while it still is the one
-- the objects were copied away from. config_rev is left alone: same bucket and
-- credentials, so the saved test result still holds.
UPDATE project_backup_targets
SET prefix = @to_prefix::text, updated_at = now()
WHERE project_id = @project_id AND prefix = @from_prefix::text;

-- name: RewriteBackupObjectKeys :execrows
-- The same move for the rows that name an object: keys under the old prefix now
-- start with the new one. Never touches a key under another prefix.
UPDATE backups
SET object_key = @to_prefix::text || substr(object_key, length(@from_prefix::text) + 1)
WHERE project_id = @project_id AND object_key IS NOT NULL AND starts_with(object_key, @from_prefix::text);
