-- +goose Up
-- Stopping a build. The panel writes the request (it never touches
-- Docker); the agent polls it while the build runs and ends the build as
-- 'cancelled'. A queued build is cancelled by the panel in the same statement.
ALTER TABLE builds
    ADD COLUMN cancel_requested_at timestamptz,
    ADD COLUMN cancel_requested_by uuid REFERENCES users (id) ON DELETE SET NULL;

-- A build whose stop was requested can never be queued or succeed again, so a
-- retry, the reaper, a restart or a late finish cannot bring it back.
ALTER TABLE builds ADD CONSTRAINT builds_cancel_final
    CHECK (cancel_requested_at IS NULL OR status NOT IN ('queued', 'succeeded'));

-- +goose Down
ALTER TABLE builds DROP CONSTRAINT builds_cancel_final;
ALTER TABLE builds
    DROP COLUMN cancel_requested_by,
    DROP COLUMN cancel_requested_at;
