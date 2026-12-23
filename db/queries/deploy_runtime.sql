-- Deploy runtime.

-- name: NewerQueuedDeploymentExists :one
-- True when the same app has a newer deployment still waiting. An older
-- queued deployment is then cancelled instead of run (a newer one will take
-- over anyway). uuidv7 ids sort by time, so (created_at, id) is a total order.
SELECT EXISTS (
    SELECT 1 FROM deployments n
    JOIN deployments d ON d.id = @id
    WHERE n.app_id = d.app_id AND n.status = 'queued' AND n.id <> d.id
      AND (n.created_at, n.id) > (d.created_at, d.id)
) AS newer_exists;

-- name: GetDeploymentBrief :one
-- What reconcile needs to judge a leftover container: where its deployment
-- stands. No rows means the deployment no longer exists.
SELECT id, app_id, status, finished_at, container_name FROM deployments WHERE id = $1;
