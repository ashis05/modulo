-- Restoring a backup into a new scratch database.

-- name: GetRestoreRequest :one
-- Never selects sealed_input: the key is read only by ClaimRestoreRequest.
SELECT id, project_id, backup_id, target, target_database_id, user_id, status, error_code, attempt, scratch_removed
FROM restore_requests WHERE id = $1;

-- name: SetRestoreTarget :execrows
-- The scratch database a running restore created. The panel shows it from here.
UPDATE restore_requests SET target_database_id = $2 WHERE id = $1 AND status = 'running';

-- name: StartRestoreAttempt :execrows
-- A new attempt (1 to 3) of a running restore: no scratch database yet, and the
-- last attempt's "removed" mark is cleared.
UPDATE restore_requests SET attempt = $2, target_database_id = NULL, scratch_removed = false
WHERE id = $1 AND status = 'running';

-- name: MarkRestoreScratchRemoved :execrows
-- The agent removed the scratch database it recorded as this request's target
-- (and only that one: the id must match). The target is cleared, so it is never
-- removed twice.
UPDATE restore_requests SET target_database_id = NULL, scratch_removed = true
WHERE id = $1 AND target_database_id = $2;
