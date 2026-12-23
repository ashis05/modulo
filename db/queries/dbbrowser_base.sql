-- Database browser queries. No SQL text, values or row data
-- are ever stored here: input is sealed to the agent, results are sealed to a
-- per-request key the panel holds in memory.

-- name: InsertDbRequest :one
INSERT INTO db_requests (project_id, database_id, user_id, op, mode, sealed_input, key_id)
VALUES (@project_id, @database_id, sqlc.narg('user_id'), @op, @mode, @sealed_input, @key_id)
RETURNING id, project_id, database_id, user_id, op, mode, status, created_at;

-- name: GetDbRequest :one
SELECT * FROM db_requests WHERE id = $1;

-- name: ClaimDbRequest :one
-- Queued to running, once. Zero rows: someone else has it, or it was cancelled.
UPDATE db_requests SET status = 'running', started_at = now()
WHERE id = $1 AND status = 'queued'
RETURNING *;

-- name: FinishDbRequest :execrows
UPDATE db_requests SET
    status = @status::text, error_code = sqlc.narg('error_code')::text,
    row_count = sqlc.narg('row_count')::integer, bytes = sqlc.narg('bytes')::integer,
    ms = sqlc.narg('ms')::integer, finished_at = now(), sealed_input = NULL
WHERE id = @id AND status IN ('queued', 'running');

-- name: NullDbRequestInput :exec
-- As soon as the agent has opened the input.
UPDATE db_requests SET sealed_input = NULL WHERE id = $1;

-- name: InsertDbResult :exec
INSERT INTO db_results (request_id, sealed_body, expires_at)
VALUES (@request_id, @sealed_body, now() + interval '2 minutes')
ON CONFLICT (request_id) DO NOTHING;

-- name: PurgeDbBrowser :exec
-- The sweep: leftover inputs after 10 minutes, expired results, metadata after 30 days.
WITH a AS (UPDATE db_requests SET sealed_input = NULL WHERE sealed_input IS NOT NULL AND created_at < now() - interval '10 minutes'),
     b AS (DELETE FROM db_results WHERE expires_at < now())
DELETE FROM db_requests WHERE created_at < now() - interval '30 days';
