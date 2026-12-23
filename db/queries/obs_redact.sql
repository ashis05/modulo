-- Redaction size limits and crash rows. No log text and no
-- values pass through here.

-- name: ObsAppSealedSizes :one
-- How many env values an app would hide and how many sealed bytes they weigh,
-- counted the way ListSealedForApp picks them (the app's value wins). The
-- redaction loader checks this BEFORE it reads or opens a single value, so a
-- project cannot make the agent allocate for values past the cap.
SELECT count(*)::integer AS n, coalesce(sum(octet_length(sealed_value)), 0)::bigint AS bytes
FROM (
    SELECT DISTINCT ON (key) key, sealed_value FROM env_vars
    WHERE project_id = @project_id AND (app_id IS NULL OR app_id = @app_id)
    ORDER BY key, (app_id IS NULL), id
) AS winning;

-- name: SetRuntimeEventLines :exec
-- The crash watcher writes the facts first and the (redacted) last lines after,
-- so a failure while reading or redacting lines can never keep the facts from
-- being recorded. Only a row that has no lines yet is changed.
UPDATE app_runtime_events SET last_lines = @last_lines::text
WHERE id = @id::bigint AND last_lines IS NULL;
