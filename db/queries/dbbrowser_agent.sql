-- Agent-side database browser queries. No SQL text, values
-- or row data is stored anywhere in these tables.

-- name: GetDbRequestCancel :one
-- The poll that backs the db_requests notification while a helper runs.
SELECT status, cancel_requested FROM db_requests WHERE id = $1;
