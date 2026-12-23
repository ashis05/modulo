-- Agent-side system backup queries. Fixed error codes only.
-- The sealed credentials are selected here and nowhere in the panel.

-- name: GetSystemBackupSettings :one
SELECT endpoint, bucket, region, prefix, sealed_credentials, key_id,
       age_recipient_db, age_recipient_keys, fingerprint_db, fingerprint_keys,
       enabled, config_rev, tested_at, test_ok, test_error_code
FROM system_backup_settings
WHERE id = 1;

-- name: SetSystemBackupTestResult :execrows
-- Stored only for the settings revision the test ran against.
UPDATE system_backup_settings
SET tested_at = now(), test_ok = $2, test_error_code = sqlc.narg(test_error_code)
WHERE id = 1 AND config_rev = $1;

-- name: InsertSystemBackup :one
INSERT INTO system_backups (kind, schedule_kind, run_id, requested_by)
VALUES ($1, $2, $3, sqlc.narg(requested_by))
RETURNING id;

-- name: FinishSystemBackupDone :execrows
UPDATE system_backups
SET status = 'done', object_key = $2, size_bytes = $3, sha256 = $4,
    recipient_fingerprint = $5, finished_at = now(), error_code = NULL
WHERE id = $1 AND status = 'running';

-- name: FinishSystemBackupFailed :execrows
UPDATE system_backups
SET status = 'failed', error_code = $2, finished_at = now()
WHERE id = $1 AND status = 'running';

-- name: FailStaleSystemBackups :execrows
-- A run that died with the agent leaves 'running' rows behind; a new run (the
-- gate is held, so none is really running) closes them as interrupted.
UPDATE system_backups
SET status = 'failed', error_code = 'interrupted', finished_at = now()
WHERE status = 'running';

-- name: ListScheduledSystemRunsSince :many
-- One row per scheduled (daily or weekly) run that started at or after the slot,
-- oldest first: when it last did anything, whether an object is still running,
-- whether any object failed. The schedule decides "due" and "retry" from these.
SELECT run_id,
       max(COALESCE(finished_at, created_at))::timestamptz AS last_at,
       COALESCE(bool_or(status = 'running'), false)::boolean AS running,
       COALESCE(bool_or(status = 'failed'), false)::boolean AS failed
FROM system_backups
WHERE schedule_kind IN ('daily', 'weekly') AND created_at >= $1
GROUP BY run_id
ORDER BY last_at, run_id;

-- name: ListSystemBackupsDone :many
-- Finished objects of one kind, newest first: one retention series.
SELECT id, object_key, schedule_kind, created_at
FROM system_backups
WHERE kind = $1 AND status = 'done'
ORDER BY created_at DESC, id DESC;

-- name: MarkSystemBackupPruned :execrows
UPDATE system_backups SET status = 'pruned', pruned_at = now(), error_code = NULL
WHERE id = $1 AND status = 'done';

-- name: SetSystemBackupPruneFailed :execrows
UPDATE system_backups SET error_code = 'prune_failed' WHERE id = $1 AND status = 'done';

-- name: MoveSystemBackupPrefix :execrows
-- backup_prefix_move, system scope. See MoveBackupTargetPrefix.
UPDATE system_backup_settings
SET prefix = @to_prefix::text, updated_at = now()
WHERE id = 1 AND prefix = @from_prefix::text;

-- name: RewriteSystemBackupObjectKeys :execrows
UPDATE system_backups
SET object_key = @to_prefix::text || substr(object_key, length(@from_prefix::text) + 1)
WHERE object_key IS NOT NULL AND starts_with(object_key, @from_prefix::text);
