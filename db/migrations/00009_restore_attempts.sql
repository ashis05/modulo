-- +goose Up
-- A failed restore removes its own empty scratch database and retries (up to
-- 3 attempts in one job). The page shows "attempt n of 3" and, at the end, that
-- the scratch database was removed. Both are plain facts, no secrets.
ALTER TABLE restore_requests
    ADD COLUMN attempt         smallint NOT NULL DEFAULT 0 CHECK (attempt BETWEEN 0 AND 3),
    ADD COLUMN scratch_removed boolean  NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE restore_requests DROP COLUMN scratch_removed, DROP COLUMN attempt;
