-- Desktop access queries. Delete this file with the desktop access block of
-- migration 00005 if desktop access is removed.

-- name: InsertDbLogin :one
INSERT INTO db_logins (database_id, project_id, user_id, access, role_name, sealed_verifier, key_id)
VALUES (@database_id, @project_id, @user_id, @access, @role_name, @sealed_verifier, @key_id)
RETURNING *;

-- name: GetDbLogin :one
SELECT * FROM db_logins WHERE id = $1;

-- name: GetLiveDbLogin :one
SELECT * FROM db_logins WHERE database_id = $1 AND user_id = $2 AND status <> 'revoked';

-- name: ListDbLoginsForDatabase :many
SELECT * FROM db_logins WHERE database_id = $1 AND status <> 'revoked' ORDER BY created_at, id;

-- name: ListLiveDbLogins :many
SELECT * FROM db_logins WHERE status IN ('pending', 'ready') ORDER BY created_at, id;

-- name: SetDbLoginStatus :execrows
UPDATE db_logins SET status = @status::text, error = sqlc.narg('error')::text WHERE id = @id;

-- name: RevokeDbLogin :execrows
-- Scrubs the verifier (the CHECK requires it).
UPDATE db_logins SET
    status = 'revoked', sealed_verifier = NULL, revoked_at = now(),
    revoked_reason = @reason::text, revoked_by = sqlc.narg('revoked_by')::uuid
WHERE id = @id AND status <> 'revoked';

-- name: InsertDbWindow :one
INSERT INTO db_access_windows (login_id, database_id, expires_at)
VALUES (@login_id, @database_id, @expires_at)
RETURNING *;

-- name: GetDbWindow :one
SELECT * FROM db_access_windows WHERE id = $1;

-- name: ListLiveDbWindows :many
SELECT * FROM db_access_windows WHERE status IN ('requested', 'open') ORDER BY expires_at, id;

-- name: ListDbWindowsForDatabase :many
SELECT * FROM db_access_windows WHERE database_id = $1 ORDER BY created_at DESC, id LIMIT 200;

-- name: SetDbWindowOpen :execrows
UPDATE db_access_windows SET status = 'open', opened_at = now() WHERE id = $1 AND status = 'requested';

-- name: CloseDbWindow :execrows
UPDATE db_access_windows SET
    status = @status::text, closed_at = now(), closed_reason = sqlc.narg('reason')::text,
    closed_by = sqlc.narg('closed_by')::uuid, error = sqlc.narg('error')::text
WHERE id = @id AND status IN ('requested', 'open');
