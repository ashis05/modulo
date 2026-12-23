-- App delete.

-- name: ListAppImageRefs :many
-- Every image ref the app ever built or deployed, for registry cleanup.
SELECT b.image_ref::text AS image_ref FROM builds b WHERE b.app_id = $1 AND b.image_ref IS NOT NULL
UNION
SELECT d.image_ref::text FROM deployments d WHERE d.app_id = $1;

-- name: CountInflightDeploymentsForProject :one
-- Queued or deploying deployments of the project's other apps, so a network is
-- not removed under a deploy that is about to start. Also the project's
-- databases that are creating or restarting: their container may not exist
-- yet, so the network must stay for the job that is building it.
SELECT ((SELECT count(*) FROM deployments d JOIN apps a ON a.id = d.app_id
        WHERE a.project_id = $1 AND a.id <> $2 AND d.status IN ('queued', 'deploying'))
     + (SELECT count(*) FROM databases db
        WHERE db.project_id = $1 AND db.status IN ('creating', 'restarting')))::bigint;

-- name: ListAppDeploymentIDs :many
-- Probe containers carry the deployment id, not the app, in their labels.
SELECT id FROM deployments WHERE app_id = $1;
