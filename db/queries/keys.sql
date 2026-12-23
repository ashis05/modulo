-- The agent's public key.

-- name: UpsertPlatformKey :exec
INSERT INTO platform_keys (name, key_id, public_key) VALUES ($1, $2, $3)
ON CONFLICT (name) DO UPDATE SET key_id = EXCLUDED.key_id, public_key = EXCLUDED.public_key;

-- name: GetPlatformKey :one
SELECT name, key_id, public_key, created_at FROM platform_keys WHERE name = $1;
