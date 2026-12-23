-- Live tail queries. Bodies are sealed before they
-- get here; no log text passes through these statements.

-- name: GetObsTailTarget :one
-- An app's CURRENT container, from the database: the app's current deployment
-- and its container name. container_name is null when nothing is live.
SELECT a.id, a.project_id, a.status AS app_status, d.container_name, d.id AS deployment_id
FROM apps a LEFT JOIN deployments d ON d.id = a.current_deployment_id
WHERE a.id = @id AND a.project_id = @project_id;

-- name: TrimObsTailResults :many
-- Deletes a tail's result rows up to max_seq (the caller keeps the newest 200). recent is true for a deleted row
-- written less than 15 s ago (the batch's expiry is 60 s after it was written),
-- that is one the browser has probably not read yet.
DELETE FROM obs_results WHERE request_id = @request_id AND seq <= @max_seq::integer
RETURNING seq, (expires_at > now() + interval '45 seconds')::boolean AS recent;

-- name: DeleteExpiredObsResultsFor :exec
DELETE FROM obs_results WHERE request_id = @request_id AND expires_at < now();
