-- Desktop access: agent-side queries. Delete this file with the desktop access
-- block of migration 00005 if desktop access is removed.
-- Nothing here selects or returns a verifier except GetDbLoginVerifier.

-- name: GetDbWindowForAgent :one
-- A window with its login and the user's panel email (the grants file uses it).
SELECT w.id AS window_id, w.login_id, w.database_id, w.status AS window_status,
       w.created_at, w.expires_at, w.closed_reason,
       l.user_id, l.project_id, l.access, l.role_name, l.status AS login_status,
       u.email, u.email_verified
FROM db_access_windows w
JOIN db_logins l ON l.id = w.login_id AND l.database_id = w.database_id
JOIN users u ON u.id = l.user_id
WHERE w.id = $1;

-- name: OpenDbWindowIfLive :execrows
-- requested -> open, only while the window has not expired. A retried open of an
-- open window changes nothing (no row matches), so it never extends the expiry.
UPDATE db_access_windows SET status = 'open', opened_at = now()
WHERE id = $1 AND status = 'requested' AND expires_at > now();

-- name: ListOpenGrantsForDatabase :many
-- The windows the gateway must honour: open, not expired, login ready, and the
-- user's email verified (the gateway matches the Access email against it).
SELECT w.id AS window_id, w.login_id, l.user_id, l.access, l.role_name, w.expires_at, u.email
FROM db_access_windows w
JOIN db_logins l ON l.id = w.login_id AND l.database_id = w.database_id
JOIN users u ON u.id = l.user_id
WHERE w.database_id = $1 AND w.status = 'open' AND w.expires_at > now() AND l.status = 'ready' AND u.email_verified
ORDER BY w.expires_at, w.id;

-- name: ExpireDbWindowsDue :many
-- Close every live window whose time is up. Returns what it closed.
UPDATE db_access_windows SET status = 'closed', closed_at = now(), closed_reason = 'expired'
WHERE status IN ('requested', 'open') AND expires_at <= now()
RETURNING id, login_id, database_id;

-- name: CloseLiveWindowsForLogin :many
UPDATE db_access_windows SET status = 'closed', closed_at = now(), closed_reason = @reason::text
WHERE login_id = @login_id AND status IN ('requested', 'open')
RETURNING id;

-- name: CloseLiveWindowsForDatabase :many
UPDATE db_access_windows SET status = 'closed', closed_at = now(), closed_reason = @reason::text
WHERE database_id = @database_id AND status IN ('requested', 'open')
RETURNING id, login_id;

-- name: ListDatabaseIDsWithLiveAccess :many
-- Databases that have a non-revoked login or a live window (the reaper's work set).
SELECT database_id FROM db_logins WHERE status <> 'revoked'
UNION
SELECT database_id FROM db_access_windows WHERE status IN ('requested', 'open');

-- name: ListLiveDbLoginsForDatabase :many
-- Logins that still need their role: pending or ready (a failed one is swept).
SELECT * FROM db_logins WHERE database_id = $1 AND status IN ('pending', 'ready') ORDER BY created_at, id;

-- name: GetDbLoginVerifier :one
-- The sealed verifier of a live login (sealed to the agent's key; never leaves the agent).
SELECT sealed_verifier, key_id FROM db_logins WHERE id = $1 AND status <> 'revoked';

-- name: GetUserAccessKinds :many
-- The kinds of every access rule that matches the user: the same match as the
-- panel's sign-in gate (panel/src/server/gate.ts checkAccess).
WITH c (match_type, value) AS (
    SELECT 'github_login', lower(u.login) FROM users u WHERE u.id = $1 AND u.login IS NOT NULL
    UNION ALL
    SELECT 'email', lower(e.email) FROM user_emails e WHERE e.user_id = $1 AND e.verified
    UNION ALL
    SELECT 'email_domain', lower(split_part(e.email, '@', 2)) FROM user_emails e WHERE e.user_id = $1 AND e.verified
)
SELECT DISTINCT r.kind FROM access_rules r JOIN c ON r.match_type = c.match_type AND r.value = c.value;

-- name: CountAuditForWindow :one
-- Audit rows of one action for one window, so a retried job does not write it twice.
SELECT count(*) FROM audit_log WHERE action = @action::text AND metadata->>'window_id' = @window_id::text;

-- name: ListDatabaseGatewayLabels :many
-- Every database with its gateway label, so a leftover gateway, route file or
-- grants directory whose database is gone can be found and removed.
SELECT id, project_id, gateway_label, status FROM databases;

-- name: ListDatabaseIDsWithLiveWindows :many
-- Databases with a requested or open window: what a switched-off feature must still take down.
SELECT DISTINCT database_id FROM db_access_windows WHERE status IN ('requested', 'open');
