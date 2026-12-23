-- What reconcile needs to requeue a lifecycle job that a
-- crash left behind. Never touches a sealed_* column.

-- name: LatestDatabaseJob :one
-- The newest job of this type for this database, any status. Reconcile reads its
-- status (is one still waiting or running?) and its requester (to repeat it).
SELECT id, status, requested_by
FROM jobs
WHERE type = @type::text AND payload->>'database_id' = @database_id::text
ORDER BY id DESC
LIMIT 1;
