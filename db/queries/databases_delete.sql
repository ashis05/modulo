-- A database delete that needed a final backup and did not get one.

-- name: BlockDatabaseDelete :execrows
-- Puts a 'deleting' database back to ready (or error, when its container is
-- down) and records why the delete stopped. A fixed code, never a message.
UPDATE databases
SET status = $2, delete_blocked_code = $3, updated_at = now()
WHERE id = $1 AND status = 'deleting';
