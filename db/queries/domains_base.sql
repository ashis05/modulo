-- Shared domain queries. More specific ones live in their own
-- db/queries/domains_<area>.sql; never hand-merge generated code.

-- name: GetDomain :one
SELECT * FROM domains WHERE id = $1;

-- name: ListDomainsForApp :many
SELECT * FROM domains WHERE app_id = $1 ORDER BY created_at, id;

-- name: ListOpenDomains :many
-- Pending and removing domains: what reconcile re-queues a job for.
SELECT * FROM domains WHERE status IN ('pending', 'removing') ORDER BY created_at, id;

-- name: ListActiveDomains :many
SELECT * FROM domains WHERE status = 'active' ORDER BY created_at, id;

-- name: CountSaasDomains :one
SELECT count(*) FROM domains WHERE mode = 'saas';

-- name: SetDomainStatus :execrows
UPDATE domains
SET status = @status::text, error = sqlc.narg('error')::text,
    activated_at = CASE WHEN @status::text = 'active' THEN COALESCE(activated_at, now()) ELSE activated_at END,
    updated_at = now()
WHERE id = @id;

-- name: SetDomainCloudflare :execrows
-- What the agent learns from Cloudflare. Null arguments leave the column as it is.
UPDATE domains
SET cf_hostname_id = COALESCE(sqlc.narg('cf_hostname_id')::text, cf_hostname_id),
    cf_dns_record_id = COALESCE(sqlc.narg('cf_dns_record_id')::text, cf_dns_record_id),
    cf_zone_id = COALESCE(sqlc.narg('cf_zone_id')::text, cf_zone_id),
    verification_status = COALESCE(sqlc.narg('verification_status')::text, verification_status),
    ssl_status = COALESCE(sqlc.narg('ssl_status')::text, ssl_status),
    records = COALESCE(sqlc.narg('records')::jsonb, records),
    last_checked_at = now(),
    updated_at = now()
WHERE id = @id;

-- name: DeleteDomain :execrows
DELETE FROM domains WHERE id = $1;

-- name: GetCfAccount :one
-- Everything except the sealed token. The agent's own query reads the sealed value.
SELECT id, project_id, name, account_id, status, error, tunnel_id, tunnel_name,
       connector_container, zones, created_by, created_at, updated_at
FROM cf_accounts WHERE id = $1;

-- name: ListCfAccountsForProject :many
SELECT id, project_id, name, account_id, status, error, tunnel_id, tunnel_name,
       connector_container, zones, created_by, created_at, updated_at
FROM cf_accounts WHERE project_id = $1 ORDER BY created_at, id;

-- name: InsertJobAt :one
-- Queue a job to run no earlier than run_after (self-requeueing poll jobs).
INSERT INTO jobs (type, payload, project_id, requested_by, run_after)
VALUES ($1, $2, $3, $4, $5)
RETURNING id;
