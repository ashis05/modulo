-- name: UpsertPlatformBaseDomain :exec
-- The agent writes APP_DOMAIN here at startup, before it serves. The database
-- refuses custom domains on it (migration 00021).
INSERT INTO platform_settings (id, base_domain) VALUES (true, $1)
ON CONFLICT (id) DO UPDATE SET base_domain = EXCLUDED.base_domain;
