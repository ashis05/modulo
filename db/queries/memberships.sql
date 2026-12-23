-- name: GetMembershipRole :one
-- The requester's role in a project. The agent re-checks this before running
-- a job. No row means no access.
SELECT m.role, u.is_platform_admin
FROM memberships m
JOIN users u ON u.id = m.user_id
WHERE m.project_id = $1 AND m.user_id = $2;

-- name: IsPlatformAdmin :one
SELECT is_platform_admin FROM users WHERE id = $1;
