-- Env vars. Values are sealed boxes; only ListSealedForApp
-- (agent) returns them.

-- name: ListEnvKeysForApp :many
-- Keys only, no values: project-level and app-level rows for the settings screens.
SELECT id, project_id, app_id, key, key_id, updated_at FROM env_vars
WHERE project_id = @project_id AND (app_id IS NULL OR app_id = @app_id)
ORDER BY key, app_id NULLS FIRST;

-- name: UpsertEnvVar :exec
INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id, created_by)
VALUES (@project_id, @app_id, @key, @sealed_value, @key_id, @created_by)
ON CONFLICT (project_id, key) WHERE app_id IS NULL
DO UPDATE SET sealed_value = EXCLUDED.sealed_value, key_id = EXCLUDED.key_id, updated_at = now();

-- name: UpsertAppEnvVar :exec
INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id, created_by)
VALUES (@project_id, @app_id, @key, @sealed_value, @key_id, @created_by)
ON CONFLICT (app_id, key) WHERE app_id IS NOT NULL
DO UPDATE SET sealed_value = EXCLUDED.sealed_value, key_id = EXCLUDED.key_id, updated_at = now();

-- name: DeleteEnvVar :execrows
DELETE FROM env_vars WHERE id = $1 AND project_id = $2;

-- name: ListSealedForApp :many
-- Agent only. Project rows and app rows merged; the app's value wins.
SELECT DISTINCT ON (key) key, sealed_value, key_id FROM env_vars
WHERE project_id = @project_id AND (app_id IS NULL OR app_id = @app_id)
ORDER BY key, (app_id IS NULL), id;
