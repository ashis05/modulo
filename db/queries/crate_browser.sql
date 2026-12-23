-- The crate file browser (agent/internal/cratebrowser). Mirrors dbbrowser_base.sql.

-- name: GetCrateRequest :one
SELECT * FROM crate_requests WHERE id = $1;

-- name: GetCrateRequestCancel :one
-- The poll that backs a cancel while an S3 call runs.
SELECT status, cancel_requested FROM crate_requests WHERE id = $1;

-- name: ClaimCrateRequest :one
-- Queued to running, once. Zero rows: someone else has it, or it was cancelled.
UPDATE crate_requests SET status = 'running', started_at = now()
WHERE id = $1 AND status = 'queued'
RETURNING *;

-- name: FinishCrateRequest :execrows
UPDATE crate_requests SET
    status = @status::text, error_code = sqlc.narg('error_code')::text,
    row_count = sqlc.narg('row_count')::integer, bytes = sqlc.narg('bytes')::bigint,
    ms = sqlc.narg('ms')::integer, finished_at = now(), sealed_input = NULL
WHERE id = @id AND status IN ('queued', 'running');

-- name: NullCrateRequestInput :exec
-- As soon as the agent has opened the input.
UPDATE crate_requests SET sealed_input = NULL WHERE id = $1;

-- name: InsertCrateResult :exec
INSERT INTO crate_results (request_id, sealed_body, expires_at)
VALUES (@request_id, @sealed_body, now() + interval '2 minutes')
ON CONFLICT (request_id) DO NOTHING;
