-- The agent's domain jobs.

-- name: GetDomainByCfHostnameID :one
-- Who owns a Cloudflare custom hostname id (adopting an existing one is only
-- safe when no row has it).
SELECT * FROM domains WHERE cf_hostname_id = $1;

-- name: ListCfHostnameIDs :many
-- Every custom hostname id the database knows (reconcile reports the rest).
SELECT cf_hostname_id::text FROM domains WHERE cf_hostname_id IS NOT NULL;

-- name: SetDomainStatusFrom :execrows
-- Move a domain only if it is still in status @from_status, so a poll that raced with
-- a removal cannot bring the domain back.
UPDATE domains
SET status = @status::text, error = sqlc.narg('error')::text,
    activated_at = CASE WHEN @status::text = 'active' THEN COALESCE(activated_at, now()) ELSE activated_at END,
    updated_at = now()
WHERE id = @id AND status = @from_status::text;

-- name: ListDomainRoutes :many
-- What the dom-<slug>.yml files are built from: active domains of active apps.
SELECT a.id AS app_id, a.slug AS app_slug, d.hostname, d.mode, d.is_primary, a.redirect_to_primary
FROM domains d JOIN apps a ON a.id = d.app_id
WHERE d.status = 'active' AND a.status = 'active'
ORDER BY a.slug, d.hostname;

-- name: InsertDomainJobIfNoneQueued :one
-- Queue a domain job to run in @delay_secs, unless one of that type is already
-- waiting for the same domain. The job that is calling is running, not queued,
-- so a polling job can re-queue itself while a "check again" cannot pile up.
INSERT INTO jobs (type, payload, project_id, requested_by, run_after)
SELECT @type::text, @payload::jsonb, @project_id::uuid, NULL, now() + make_interval(secs => @delay_secs::float8)
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text AND status = 'queued' AND payload ->> 'domain_id' = @payload::jsonb ->> 'domain_id'
)
RETURNING id;

-- name: InsertDomainJobIfNoneOpen :one
-- Same, but a running job counts too (reconcile must not queue next to a live poll).
INSERT INTO jobs (type, payload, project_id, requested_by, run_after)
SELECT @type::text, @payload::jsonb, @project_id::uuid, NULL, now()
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text AND status IN ('queued', 'running') AND payload ->> 'domain_id' = @payload::jsonb ->> 'domain_id'
)
RETURNING id;

-- name: GetAppRedirectToPrimary :one
-- The per-app switch for redirecting the default address to the primary domain.
SELECT redirect_to_primary FROM apps WHERE id = $1;
