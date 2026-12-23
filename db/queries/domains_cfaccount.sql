-- Connected Cloudflare accounts (Mode 2).
-- Only the agent reads the sealed token, with the one query that names it.

-- name: GetCfAccountSealed :one
-- The only query that returns the sealed token. The agent opens it; nothing else may select it.
SELECT sealed_api_token, key_id FROM cf_accounts WHERE id = $1;

-- name: ListCfAccounts :many
-- Every account, without the sealed token (reconcile).
SELECT id, project_id, name, account_id, status, error, tunnel_id, tunnel_name,
       connector_container, zones, created_by, created_at, updated_at
FROM cf_accounts ORDER BY created_at, id;

-- name: GetProjectSlug :one
SELECT slug FROM projects WHERE id = $1;

-- name: SetCfAccountStatus :execrows
-- Move an account, but never back out of 'disconnecting'.
UPDATE cf_accounts
SET status = @status::text, error = sqlc.narg('error')::text, updated_at = now()
WHERE id = @id AND (status <> 'disconnecting' OR @status::text = 'disconnecting');

-- name: SetCfAccountTunnel :execrows
UPDATE cf_accounts
SET tunnel_id = @tunnel_id::text, tunnel_name = @tunnel_name::text, updated_at = now()
WHERE id = @id AND status <> 'disconnecting';

-- name: SetCfAccountConnected :execrows
UPDATE cf_accounts
SET status = 'connected', error = NULL, connector_container = @connector_container::text,
    zones = @zones::jsonb, updated_at = now()
WHERE id = @id AND status <> 'disconnecting';

-- name: DeleteCfAccount :execrows
DELETE FROM cf_accounts WHERE id = $1;

-- name: ListDomainsForCfAccount :many
SELECT * FROM domains WHERE cf_account_id = $1 ORDER BY created_at, id;

-- name: ListTunnelDomains :many
-- The hostnames a tunnel's ingress is rebuilt from: the active domains of the
-- account, plus the one being added (@include_id, or the nil uuid). A removing
-- domain is never in the list, so its rule goes first.
SELECT hostname FROM domains
WHERE cf_account_id = @cf_account_id AND (status = 'active' OR id = @include_id::uuid)
ORDER BY hostname;

-- name: ListOpenAccountDomains :many
-- Pending and removing Mode 2 domains (reconcile queues a job for each one that has none).
SELECT * FROM domains WHERE mode = 'account' AND status IN ('pending', 'removing') ORDER BY created_at, id;

-- name: InsertCfJobIfNoneOpen :one
-- Queue a cf_connect or cf_disconnect job for an account unless one is queued or running.
INSERT INTO jobs (type, payload, project_id, requested_by, run_after)
SELECT @type::text, @payload::jsonb, @project_id::uuid, NULL, now()
WHERE NOT EXISTS (
    SELECT 1 FROM jobs
    WHERE type = @type::text AND status IN ('queued', 'running') AND payload ->> 'cf_account_id' = @payload::jsonb ->> 'cf_account_id'
)
RETURNING id;
