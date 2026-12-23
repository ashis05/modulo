-- +goose Up
-- The release command, rollbacks and pre-release snapshots.
--
-- Notes:
--   * snapshots are encrypted: release_snapshots has key_id and plain_bytes, and
--     the file name ends in .dump.age;
--   * a member's "Undo last migration" or "Restore database" files an approval
--     request: change_requests gets the kinds release_rollback and
--     release_restore, and a release_snapshot_id column for the restore.
--
-- Delete rules this file keeps: deleting a project, app, database, user or
-- deployment is never blocked by these tables. Where a composite foreign key uses
-- ON DELETE SET NULL, only the nullable reference column is nulled, and every
-- CHECK stays satisfiable after the SET NULL.

-- 1. The app's settings. A command is one line of the user's own shell text:
-- 1 to 1024 characters, no control characters (C0, DEL, C1: so no newline, ESC
-- or NUL), and not only whitespace. The parser has the same rules.
ALTER TABLE apps
    ADD COLUMN release_command         text
        CONSTRAINT apps_release_command_ok CHECK (
            release_command IS NULL OR (
                char_length(release_command) BETWEEN 1 AND 1024
                AND release_command !~ '[\u0001-\u001f\u007f-\u009f]'
                AND release_command !~ '^\s*$')),
    ADD COLUMN release_timeout_seconds integer NOT NULL DEFAULT 600
        CONSTRAINT apps_release_timeout_ok CHECK (release_timeout_seconds BETWEEN 30 AND 1800),
    ADD COLUMN rollback_command        text
        CONSTRAINT apps_rollback_command_ok CHECK (
            rollback_command IS NULL OR (
                char_length(rollback_command) BETWEEN 1 AND 1024
                AND rollback_command !~ '[\u0001-\u001f\u007f-\u009f]'
                AND rollback_command !~ '^\s*$'));

-- 2. The three new keys may be file-owned. The Go list (contracts.ManagedFields)
-- and the panel's list must stay equal to this one (a test checks).
ALTER TABLE apps DROP CONSTRAINT apps_managed_fields_known;
ALTER TABLE apps ADD CONSTRAINT apps_managed_fields_known CHECK (
    managed_fields <@ ARRAY['root', 'port', 'health', 'health_timeout', 'memory', 'cpu', 'read_only', 'databases',
                            'release', 'release_timeout', 'rollback']::text[]);

-- 3. One row per release, rollback command or restore.
CREATE TABLE release_runs (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    app_id           uuid        NOT NULL,
    project_id       uuid        NOT NULL,
    kind             text        NOT NULL CHECK (kind IN ('release', 'rollback_command', 'restore')),
    -- Required for a release (the deploy it ran for), null otherwise.
    deployment_id    uuid,
    -- queued is for the two actions until the agent claims them.
    status           text        NOT NULL DEFAULT 'queued'
                     CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'timed_out', 'cancelled', 'skipped')),
    -- The command as run, so the history stays true after the setting changes.
    command          text
                     CHECK (command IS NULL OR (
                         char_length(command) BETWEEN 1 AND 1024
                         AND command !~ '[\u0001-\u001f\u007f-\u009f]')),
    commit_sha       text        CHECK (commit_sha ~ '^[0-9a-f]{40}$'),
    exit_code        integer     CHECK (exit_code BETWEEN 0 AND 255),
    -- Fixed codes only (contracts.ReleaseErr*), never output.
    error_code       text        CHECK (error_code ~ '^[a-z][a-z0-9_]{0,39}$'),
    -- Null for a push-triggered release; nulled when the user is deleted.
    requested_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    -- The request that was approved to run this, if a member asked.
    change_request_id uuid       REFERENCES change_requests (id) ON DELETE SET NULL,
    -- Restore only: the snapshot restored. Nulled if the snapshot row goes.
    snapshot_id      uuid,
    -- A release: the range of deployment_log_lines for that deployment.
    log_from_seq     integer     CHECK (log_from_seq >= 0),
    log_to_seq       integer     CHECK (log_to_seq >= 0),
    started_at       timestamptz,
    finished_at      timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT release_runs_id_app_uk UNIQUE (id, app_id),
    FOREIGN KEY (app_id, project_id) REFERENCES apps (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (deployment_id, app_id) REFERENCES deployments (id, app_id) ON DELETE CASCADE,

    CONSTRAINT release_runs_kind_deployment CHECK ((kind = 'release') = (deployment_id IS NOT NULL)),
    CONSTRAINT release_runs_kind_command CHECK ((kind = 'restore') = (command IS NULL)),
    CONSTRAINT release_runs_kind_snapshot CHECK (kind = 'restore' OR snapshot_id IS NULL),
    CONSTRAINT release_runs_kind_logs CHECK (
        kind = 'release' OR (log_from_seq IS NULL AND log_to_seq IS NULL)),
    CONSTRAINT release_runs_log_range CHECK (log_to_seq IS NULL OR (log_from_seq IS NOT NULL AND log_to_seq >= log_from_seq)),
    -- Waiting or running: not finished. Anything else: finished.
    CONSTRAINT release_runs_finished CHECK ((status IN ('queued', 'running')) = (finished_at IS NULL))
);
CREATE INDEX release_runs_app_idx ON release_runs (app_id, created_at DESC);
CREATE INDEX release_runs_project_idx ON release_runs (project_id, created_at DESC);
CREATE INDEX release_runs_deployment_idx ON release_runs (deployment_id) WHERE deployment_id IS NOT NULL;
CREATE INDEX release_runs_request_idx ON release_runs (change_request_id) WHERE change_request_id IS NOT NULL;
-- One queued or running action per app: the claim, and the "one rollback at a
-- time" rule, in the database.
CREATE UNIQUE INDEX release_runs_one_action ON release_runs (app_id)
    WHERE kind <> 'release' AND status IN ('queued', 'running');

-- Output of a rollback command or a restore (a release's output is in
-- deployment_log_lines). Same redaction and cap as deployment logs.
CREATE TABLE release_log_lines (
    run_id uuid        NOT NULL REFERENCES release_runs (id) ON DELETE CASCADE,
    seq    integer     NOT NULL,
    ts     timestamptz NOT NULL,
    line   text        NOT NULL,
    PRIMARY KEY (run_id, seq)
);
CREATE INDEX release_log_lines_ts_idx ON release_log_lines (ts);

-- 4. Snapshots: encrypted pg_dump files on the agent's volume. The file holds
-- ciphertext only; key_id says which key encrypted it (first 12 hex of the
-- sha256 of the age recipient, as backups.recipient_fingerprint).
CREATE TABLE release_snapshots (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    database_id    uuid        NOT NULL,
    app_id         uuid        NOT NULL,
    project_id     uuid        NOT NULL,
    release_run_id uuid,
    kind           text        NOT NULL CHECK (kind IN ('pre_release', 'pre_restore')),
    status         text        NOT NULL DEFAULT 'writing'
                   CHECK (status IN ('writing', 'ready', 'failed', 'skipped_too_large', 'pruned')),
    -- Size of the encrypted file on disk, and of the dump before encryption
    -- (the per-snapshot cap applies to the second).
    bytes          bigint      CHECK (bytes >= 0),
    plain_bytes    bigint      CHECK (plain_bytes >= 0),
    sha256         text        CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    key_id         text        CHECK (key_id ~ '^[0-9a-f]{12}$'),
    -- The server's major version: a restore into a different major is refused.
    pg_major       integer     CHECK (pg_major BETWEEN 9 AND 99),
    -- A generated uuid, never anything a user chose.
    file_name      text        CHECK (file_name ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.dump\.age$'),
    created_at     timestamptz NOT NULL DEFAULT now(),
    pruned_at      timestamptz,

    CONSTRAINT release_snapshots_id_app_uk UNIQUE (id, app_id),
    CONSTRAINT release_snapshots_file_uk UNIQUE (file_name),
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (app_id, project_id) REFERENCES apps (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (release_run_id, app_id) REFERENCES release_runs (id, app_id) ON DELETE SET NULL (release_run_id),

    CONSTRAINT release_snapshots_ready CHECK (
        status <> 'ready' OR (bytes IS NOT NULL AND plain_bytes IS NOT NULL AND sha256 IS NOT NULL
                              AND key_id IS NOT NULL AND pg_major IS NOT NULL AND file_name IS NOT NULL)),
    CONSTRAINT release_snapshots_pruned CHECK ((status = 'pruned') = (pruned_at IS NOT NULL))
);
CREATE INDEX release_snapshots_db_idx ON release_snapshots (database_id, created_at DESC);
CREATE INDEX release_snapshots_app_idx ON release_snapshots (app_id, created_at DESC);
CREATE INDEX release_snapshots_run_idx ON release_snapshots (release_run_id) WHERE release_run_id IS NOT NULL;

-- A restore names its snapshot.
ALTER TABLE release_runs
    ADD CONSTRAINT release_runs_snapshot_fk FOREIGN KEY (snapshot_id, app_id)
        REFERENCES release_snapshots (id, app_id) ON DELETE SET NULL (snapshot_id);

-- Safety net: at most 3 ready snapshots of one kind per database. The agent
-- prunes first, in the same transaction as the file delete.
-- +goose StatementBegin
CREATE FUNCTION release_snapshots_keep_three() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('release_snapshots:' || NEW.database_id::text, 0));
    IF (SELECT count(*) FROM release_snapshots
         WHERE database_id = NEW.database_id AND kind = NEW.kind AND status = 'ready' AND id <> NEW.id) >= 3 THEN
        RAISE EXCEPTION 'a database keeps at most 3 ready % snapshots', NEW.kind USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER release_snapshots_keep_three BEFORE INSERT OR UPDATE OF status, kind, database_id ON release_snapshots
    FOR EACH ROW WHEN (NEW.status = 'ready') EXECUTE FUNCTION release_snapshots_keep_three();

-- 5. Approval requests for a member's undo or restore. Same table and gate as
-- builds, redeploys and rollbacks.
ALTER TABLE change_requests DROP CONSTRAINT change_requests_kind_check;
ALTER TABLE change_requests ADD CONSTRAINT change_requests_kind_check CHECK (
    kind IN ('push', 'build', 'redeploy', 'rollback', 'release_rollback', 'release_restore'));
ALTER TABLE change_requests
    ADD COLUMN release_snapshot_id uuid,
    ADD FOREIGN KEY (release_snapshot_id, app_id)
        REFERENCES release_snapshots (id, app_id) ON DELETE SET NULL (release_snapshot_id),
    -- Only a restore names a snapshot, and while it waits it must still have one.
    -- After the snapshot is gone the request has been failed (trigger below).
    ADD CONSTRAINT change_requests_kind_release CHECK (
        (kind = 'release_restore' OR release_snapshot_id IS NULL)
        AND (kind <> 'release_restore' OR release_snapshot_id IS NOT NULL OR status NOT IN ('pending', 'applying'))
        AND (kind NOT IN ('release_rollback', 'release_restore') OR source_deployment_id IS NULL)
    );
CREATE INDEX change_requests_snapshot_idx ON change_requests (release_snapshot_id) WHERE release_snapshot_id IS NOT NULL;
-- One waiting undo or restore per app and kind (a second click is the same ask).
CREATE UNIQUE INDEX change_requests_one_pending_release ON change_requests (app_id, kind)
    WHERE kind IN ('release_rollback', 'release_restore') AND status = 'pending';

-- +goose StatementBegin
CREATE FUNCTION change_requests_snapshot_gone() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status IN ('pending', 'applying') AND NEW.kind = 'release_restore' THEN
        NEW.status := 'failed';
        NEW.error := 'the snapshot this request was for no longer exists';
        NEW.updated_at := now();
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER change_requests_snapshot_gone BEFORE UPDATE OF release_snapshot_id ON change_requests
    FOR EACH ROW WHEN (NEW.release_snapshot_id IS NULL AND OLD.release_snapshot_id IS NOT NULL)
    EXECUTE FUNCTION change_requests_snapshot_gone();

-- +goose Down
-- Requests for the new kinds cannot exist under the old CHECK.
DELETE FROM change_requests WHERE kind IN ('release_rollback', 'release_restore');
DROP TRIGGER change_requests_snapshot_gone ON change_requests;
DROP FUNCTION change_requests_snapshot_gone();
DROP INDEX change_requests_one_pending_release;
DROP INDEX change_requests_snapshot_idx;
ALTER TABLE change_requests
    DROP CONSTRAINT change_requests_kind_release,
    DROP COLUMN release_snapshot_id;
ALTER TABLE change_requests DROP CONSTRAINT change_requests_kind_check;
ALTER TABLE change_requests ADD CONSTRAINT change_requests_kind_check CHECK (
    kind IN ('push', 'build', 'redeploy', 'rollback'));

ALTER TABLE release_runs DROP CONSTRAINT release_runs_snapshot_fk;
DROP TRIGGER release_snapshots_keep_three ON release_snapshots;
DROP FUNCTION release_snapshots_keep_three();
DROP TABLE release_snapshots;
DROP TABLE release_log_lines;
DROP TABLE release_runs;

-- The old list rejects the three new names, so take them out of existing rows
-- first. A file-owned field that is freed keeps its value, as a freed field does.
UPDATE apps SET managed_fields = ARRAY(
    SELECT f FROM unnest(managed_fields) AS f WHERE f NOT IN ('release', 'release_timeout', 'rollback'))
WHERE managed_fields && ARRAY['release', 'release_timeout', 'rollback']::text[];
ALTER TABLE apps DROP CONSTRAINT apps_managed_fields_known;
ALTER TABLE apps ADD CONSTRAINT apps_managed_fields_known CHECK (
    managed_fields <@ ARRAY['root', 'port', 'health', 'health_timeout', 'memory', 'cpu', 'read_only', 'databases']::text[]);
ALTER TABLE apps
    DROP COLUMN rollback_command,
    DROP COLUMN release_timeout_seconds,
    DROP COLUMN release_command;
