-- name: GetDelivery :one
SELECT * FROM github_deliveries WHERE delivery_id = $1;

-- name: MarkDeliveryProcessed :exec
UPDATE github_deliveries SET processed_at = now() WHERE delivery_id = $1;

-- name: DeleteOldDeliveries :execrows
DELETE FROM github_deliveries WHERE delivery_id IN (
    SELECT delivery_id FROM github_deliveries WHERE received_at < @cutoff::timestamptz LIMIT 5000);

-- name: UpsertInstallation :exec
INSERT INTO github_installations (installation_id, account_login, account_type)
VALUES ($1, $2, $3)
ON CONFLICT (installation_id) DO UPDATE
SET account_login = EXCLUDED.account_login, account_type = EXCLUDED.account_type, updated_at = now();

-- name: DeleteInstallation :exec
DELETE FROM github_installations WHERE installation_id = $1;

-- name: SuspendInstallation :exec
-- Pass a null suspended_at to unsuspend.
UPDATE github_installations SET suspended_at = $2, updated_at = now() WHERE installation_id = $1;

-- name: UpsertRepo :exec
INSERT INTO github_repos (repo_id, installation_id, full_name, private, default_branch)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repo_id) DO UPDATE
SET installation_id = EXCLUDED.installation_id, full_name = EXCLUDED.full_name,
    private = EXCLUDED.private, updated_at = now();
-- default_branch is kept on conflict: webhook payloads for installations do
-- not carry it, so the value passed in is only a placeholder for new rows.

-- name: SetRepoDefaultBranch :exec
UPDATE github_repos SET default_branch = $2, updated_at = now() WHERE repo_id = $1;

-- name: CountAppsUsingInstallation :one
SELECT count(*) FROM apps a JOIN github_repos r ON r.repo_id = a.repo_id
WHERE r.installation_id = $1;

-- name: DeleteRepo :execrows
-- Never deletes a repo an app still uses (the FK would refuse anyway).
DELETE FROM github_repos r
WHERE r.repo_id = $1 AND NOT EXISTS (SELECT 1 FROM apps a WHERE a.repo_id = r.repo_id);

-- name: AppsForPush :many
-- Active apps only (not deleting ones), and not those in suspended installations.
SELECT a.id, a.project_id, a.slug, a.root_dir
FROM apps a
JOIN github_repos r ON r.repo_id = a.repo_id
JOIN github_installations i ON i.installation_id = r.installation_id
WHERE a.repo_id = $1 AND a.production_branch = $2 AND a.status = 'active' AND i.suspended_at IS NULL;

-- Pushes, config sources and push requests.

-- name: GetUserIDByGithubAccount :one
-- The user whose GitHub account has this id (accounts.account_id is the GitHub user id).
SELECT user_id FROM accounts WHERE provider_id = 'github' AND account_id = @github_id::text;

-- name: ConfigSourceForPush :one
-- The config source fed by this repo and branch, unless its installation is suspended.
SELECT cs.* FROM config_sources cs
JOIN github_repos r ON r.repo_id = cs.repo_id
JOIN github_installations i ON i.installation_id = r.installation_id
WHERE cs.repo_id = @repo_id AND cs.branch = @branch AND i.suspended_at IS NULL;

-- name: GetConfigSource :one
SELECT * FROM config_sources WHERE id = $1;

-- name: ConfigSourceConnected :one
-- Is this repo and branch connected to a config source (the build's version 2 note)?
SELECT EXISTS (SELECT 1 FROM config_sources WHERE repo_id = @repo_id AND branch = @branch);

-- name: RecordConfigSync :execrows
-- The result of reading modulo.yml at a commit. Only the source that still exists.
UPDATE config_sources
SET status = @status::text, problems = @problems::jsonb, last_commit_sha = @commit_sha::text,
    last_synced_at = now(), updated_at = now()
WHERE id = @id;

-- name: SetConfigSourceProblems :execrows
-- Keeps the status and the last commit; replaces the problem lines (a plan that cannot be applied).
UPDATE config_sources SET status = @status::text, problems = @problems::jsonb, updated_at = now() WHERE id = @id;

-- name: LockPushDecision :exec
-- Serialises everything that decides, supersedes or inserts push requests for one
-- project, repo and branch (key from configplan.PushLockKey). Released at commit.
SELECT pg_advisory_xact_lock(hashtextextended(@key::text, 0));

-- name: NewerPushDeliveryExists :one
-- Has a push to this repo and ref been received after the given point (received_at,
-- then delivery id as the tie-break)? A delivery never counts against itself.
SELECT EXISTS (
    SELECT 1 FROM github_deliveries g
    WHERE g.event = 'push'
      AND g.payload->'repository'->>'id' = @repo_id::text
      AND g.payload->>'ref' = @ref::text
      AND (g.received_at, g.delivery_id) > (@received_at::timestamptz, @delivery_id::uuid)
);

-- name: PushRequestSince :one
-- A re-run of the same config_sync job: a push request for this commit and source was
-- already made after the event (delivery or job) was received. A new event at the same
-- commit is received later than any earlier request, so it is decided afresh.
SELECT EXISTS (
    SELECT 1 FROM change_requests
    WHERE project_id = @project_id AND kind = 'push' AND repo_id = @repo_id AND branch = @branch
      AND commit_sha = @commit_sha AND config_source_id IS NOT DISTINCT FROM sqlc.narg('config_source_id')::uuid
      AND created_at > @since::timestamptz
);

-- name: SupersedePendingPush :many
-- A newer push replaces the pending push request of the project, repo and branch.
UPDATE change_requests SET status = 'superseded', updated_at = now()
WHERE project_id = @project_id AND kind = 'push' AND repo_id = @repo_id AND branch = @branch AND status = 'pending'
RETURNING id;

-- name: SupersedeOpenPush :many
-- For an admin's direct build: an older push request that is pending OR already
-- approved but not yet applying-to-completion (applying) must not build after this
-- newer push. change_apply locks its row and skips anything not applying.
UPDATE change_requests SET status = 'superseded', updated_at = now()
WHERE project_id = @project_id AND kind = 'push' AND repo_id = @repo_id AND branch = @branch AND status IN ('pending', 'applying')
RETURNING id;

-- name: InsertPushRequest :one
-- status is pending (a member's push) or applying (an admin's push, decided by the pusher).
INSERT INTO change_requests (
    project_id, kind, status, repo_id, branch, config_source_id, commit_sha, commit_message,
    requested_by, pusher_github_id, pusher_login, plan, plan_hash, decided_by, decided_at
) VALUES (
    @project_id, 'push', @status::text, @repo_id, @branch, sqlc.narg('config_source_id'), @commit_sha, left(@commit_message::text, 200),
    sqlc.narg('requested_by'), sqlc.narg('pusher_github_id'), sqlc.narg('pusher_login'), @plan::jsonb, @plan_hash,
    sqlc.narg('decided_by'), CASE WHEN @status::text = 'applying' THEN now() END
) RETURNING id;

-- name: GetRepoForSync :one
SELECT r.repo_id, r.full_name, r.installation_id, i.suspended_at
FROM github_repos r JOIN github_installations i ON i.installation_id = r.installation_id
WHERE r.repo_id = $1;
