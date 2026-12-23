-- App lifecycle. Settings reads stay in the panel.

-- name: GetApp :one
SELECT id, project_id, slug, port, status, current_deployment_id FROM apps WHERE id = $1;

-- name: SetAppDeleting :execrows
UPDATE apps SET status = 'deleting', updated_at = now() WHERE id = $1 AND status = 'active';

-- name: DeleteApp :execrows
-- Cascades to builds, deployments, log lines and app-level env vars.
DELETE FROM apps WHERE id = $1;

-- name: ListAppsByProject :many
SELECT id, slug, status FROM apps WHERE project_id = $1;

-- name: ListAllApps :many
SELECT a.id, a.slug, a.port, a.status, a.project_id, p.slug AS project_slug, p.subnet_index
FROM apps a JOIN projects p ON p.id = a.project_id;

-- name: AppSlugExists :one
-- The old-address redirect of app "foo-app" must not cover the new
-- address of app "foo" (the transition collision). Any status counts.
SELECT EXISTS (SELECT 1 FROM apps WHERE slug = $1);

-- What the config planner reads (agent/internal/configplan). Names,
-- numbers and flags only: no env values, no secrets.

-- name: PlanListApps :many
-- Every app of the project on one repo and branch, in any status.
SELECT slug, status, root_dir, port, health_path, health_timeout_seconds, memory_mb, cpu_millis,
       read_only_rootfs, config_source_id, managed_fields
FROM apps
WHERE project_id = @project_id AND repo_id = @repo_id AND production_branch = @branch
ORDER BY slug;

-- name: PlanListTakenSlugs :many
-- Slugs of every app that is NOT in this project on this repo and branch. The
-- plan only says "taken", never where.
SELECT slug FROM apps
WHERE NOT (project_id = @project_id AND repo_id = @repo_id AND production_branch = @branch)
ORDER BY slug;

-- name: PlanListLinks :many
SELECT a.slug AS app_slug, d.slug AS database_slug, l.env_key, l.config_source_id
FROM database_links l
JOIN apps a ON a.id = l.app_id
JOIN databases d ON d.id = l.database_id
WHERE l.project_id = @project_id
ORDER BY a.slug, d.slug, l.env_key;

-- name: PlanListEnvKeys :many
-- Env var names only. app_slug is null for a project-level variable.
SELECT a.slug AS app_slug, e.key
FROM env_vars e LEFT JOIN apps a ON a.id = e.app_id
WHERE e.project_id = @project_id
ORDER BY e.key, a.slug NULLS FIRST;
