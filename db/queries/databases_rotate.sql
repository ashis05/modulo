-- Password rotation. No extra column: a rotation that is
-- sealed but not yet applied is marked by databases.error holding a fixed
-- marker text, which the panel shows and reconcile repairs.

-- name: SetDatabasePasswordPending :one
-- Step 1 of a rotation: store the new sealed app password and the marker in ONE
-- statement. Only a ready database whose password is still the one the caller
-- read changes, so two rotations cannot both win.
UPDATE databases
SET sealed_password = @new_sealed_password, error = @marker::text, updated_at = now()
WHERE id = @id AND status = 'ready' AND sealed_password = @old_sealed_password
RETURNING *;

-- name: ClearDatabaseRotationMarker :execrows
-- Last step: the row's password is applied. Clears the marker and nothing else.
UPDATE databases SET error = NULL, updated_at = now()
WHERE id = @id AND error = @marker::text;

-- name: ListRotationRedeployTargets :many
-- Linked apps of a database that have a live deployment and no queued one yet
-- (a retry of the rotation must not queue a second redeploy). The columns are
-- exactly what a redeploy copies from the live deployment.
SELECT a.id AS app_id, a.project_id, d.build_id, d.image_ref, d.commit_sha, d.commit_message
FROM database_links l
JOIN apps a ON a.id = l.app_id AND a.status = 'active'
JOIN deployments d ON d.id = a.current_deployment_id AND d.status = 'live'
WHERE l.database_id = $1
  AND NOT EXISTS (SELECT 1 FROM deployments q WHERE q.app_id = a.id AND q.status = 'queued')
ORDER BY a.created_at, a.id;
