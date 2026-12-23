-- +goose Up
-- Per-project backups, restores and SQL dump downloads.
-- The project-backup schema; the system backup tables come in migration 8.
--
-- Nothing in these tables holds a plaintext secret, a private key, SQL or a dump
-- byte. S3 credentials are sealed in the browser to the agent's key (the panel
-- stores bytes it cannot open). A restore's private key is sealed the same way
-- and nulled by the agent the moment it opens it. Dump chunks are sealed to a
-- per-request key that only the panel's memory holds. Error columns hold fixed
-- codes, never a message.

-- One bring-your-own bucket per project, plus the age PUBLIC key its backups
-- are encrypted to. The private key never reaches the server.
CREATE TABLE project_backup_targets (
    project_id            uuid PRIMARY KEY REFERENCES projects (id) ON DELETE CASCADE,
    -- https://host[:port], no userinfo, no path (R2: https://<account>.r2.cloudflarestorage.com).
    endpoint              text        NOT NULL CHECK (
        endpoint ~ '^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$'),
    -- The S3 bucket naming rule (3 to 63 of a-z 0-9 . -, starting and ending alphanumeric).
    bucket                text        NOT NULL CHECK (
        bucket ~ '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$' AND bucket !~ '\.\.'),
    region                text        NOT NULL DEFAULT 'auto' CHECK (region ~ '^[a-z0-9-]{1,32}$'),
    -- Every object key starts with this. Never empty, never starts with '/', always ends in '/'.
    prefix                text        NOT NULL DEFAULT 'modulo/' CHECK (
        prefix ~ '^[A-Za-z0-9._/-]{1,128}$' AND prefix LIKE '%/' AND prefix !~ '\.\.'
        AND prefix NOT LIKE '/%'),
    -- JSON {access_key_id, secret_access_key}, sealed to the agent in the browser.
    sealed_credentials    bytea       NOT NULL CHECK (octet_length(sealed_credentials) BETWEEN 49 AND 2048),
    key_id                text        NOT NULL CHECK (length(key_id) BETWEEN 1 AND 64),
    -- age X25519 recipient (bech32: lower-case, no 1, b, i or o after the separator).
    age_recipient         text        NOT NULL CHECK (age_recipient ~ '^age1[02-9ac-hj-np-z]{58}$'),
    -- First 12 hex of sha256(age_recipient). Shown in the panel, stamped on every backup.
    recipient_fingerprint text        NOT NULL CHECK (recipient_fingerprint ~ '^[0-9a-f]{12}$'),
    include_redis         boolean     NOT NULL DEFAULT false,
    enabled               boolean     NOT NULL DEFAULT true,
    -- Bumped by the panel whenever the endpoint, bucket, prefix, credentials or
    -- recipient change. A test result is stored only for the revision it ran against,
    -- so a slow test of the old settings can never mark the new ones as tested.
    config_rev            integer     NOT NULL DEFAULT 1 CHECK (config_rev >= 1),
    tested_at             timestamptz,
    test_ok               boolean,
    test_error_code       text        CHECK (test_error_code ~ '^[a-z_]{3,32}$'),
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    updated_by            uuid        REFERENCES users (id) ON DELETE SET NULL,
    CONSTRAINT project_backup_targets_test_shape CHECK (
        (test_ok IS NULL AND tested_at IS NULL AND test_error_code IS NULL)
        OR (test_ok IS NOT NULL AND tested_at IS NOT NULL))
);

-- One row per backup attempt. The row is the index; the bucket holds the bytes.
-- database_id has NO foreign key on purpose: a deleted database keeps its history
-- (the panel shows database_slug). project_id cascades: the project is the
-- bucket's owner, and a project with databases cannot be deleted anyway.
CREATE TABLE backups (
    id                    uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id            uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    database_id           uuid        NOT NULL,
    database_slug         text        NOT NULL,
    database_kind         text        NOT NULL CHECK (database_kind IN ('postgres', 'redis')),
    -- The image major, so a restore can warn about a cross-major restore.
    engine_version        text        CHECK (engine_version ~ '^[0-9]{1,2}$'),
    kind                  text        NOT NULL CHECK (kind IN ('daily', 'weekly', 'final', 'manual')),
    status                text        NOT NULL DEFAULT 'queued'
                          CHECK (status IN ('queued', 'running', 'done', 'failed', 'pruned')),
    object_key            text        CHECK (length(object_key) <= 1024),
    -- Ciphertext size and sha256 (of the object as stored).
    size_bytes            bigint      CHECK (size_bytes >= 0),
    sha256                bytea       CHECK (octet_length(sha256) = 32),
    recipient_fingerprint text        CHECK (recipient_fingerprint ~ '^[0-9a-f]{12}$'),
    error_code            text        CHECK (error_code ~ '^[a-z_]{3,32}$'),
    requested_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at            timestamptz NOT NULL DEFAULT now(),
    started_at            timestamptz,
    finished_at           timestamptz,
    pruned_at             timestamptz,
    -- A finished backup names its object, size and hash; a pruned one keeps the row.
    CONSTRAINT backups_done_has_object CHECK (
        status NOT IN ('done') OR (object_key IS NOT NULL AND size_bytes IS NOT NULL AND sha256 IS NOT NULL))
);
CREATE INDEX backups_database_idx ON backups (database_id, kind, created_at DESC);
CREATE INDEX backups_project_idx  ON backups (project_id, created_at DESC);
-- One backup at a time per database.
CREATE UNIQUE INDEX backups_one_open_per_database ON backups (database_id) WHERE status IN ('queued', 'running');

-- A restore of one backup. The user's private key arrives sealed to the agent in
-- sealed_input and is nulled as soon as the agent opens it; a sweep nulls leftovers
-- after 10 minutes. A finished row never holds it (CHECK).
CREATE TABLE restore_requests (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id        uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    backup_id         uuid        NOT NULL REFERENCES backups (id) ON DELETE CASCADE,
    target            text        NOT NULL CHECK (target IN ('scratch', 'same')),
    -- The database restored into (a new scratch database, or the same one). No FK: it may be deleted.
    target_database_id uuid,
    user_id           uuid        REFERENCES users (id) ON DELETE SET NULL,
    status            text        NOT NULL DEFAULT 'queued'
                      CHECK (status IN ('queued', 'running', 'done', 'failed')),
    sealed_input      bytea       CHECK (octet_length(sealed_input) <= 4096),
    key_id            text        CHECK (length(key_id) BETWEEN 1 AND 64),
    error_code        text        CHECK (error_code ~ '^[a-z_]{3,32}$'),
    created_at        timestamptz NOT NULL DEFAULT now(),
    started_at        timestamptz,
    finished_at       timestamptz,
    CONSTRAINT restore_requests_no_key_when_finished CHECK (
        status IN ('queued', 'running') OR sealed_input IS NULL)
);
CREATE INDEX restore_requests_project_idx ON restore_requests (project_id, created_at DESC);
CREATE INDEX restore_requests_open_idx    ON restore_requests (created_at) WHERE status IN ('queued', 'running');

-- SQL dump downloads.
CREATE TABLE db_dumps (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id    uuid        NOT NULL,
    database_id   uuid        NOT NULL,
    user_id       uuid        REFERENCES users (id) ON DELETE SET NULL,
    status        text        NOT NULL DEFAULT 'queued'
                  CHECK (status IN ('queued', 'running', 'ready', 'downloading', 'done', 'failed', 'expired')),
    -- The per-request X25519 PUBLIC key the chunks are sealed to (the private half
    -- lives in the panel's memory), sealed to the agent like a db_requests input.
    sealed_input  bytea       CHECK (octet_length(sealed_input) <= 4096),
    key_id        text        CHECK (length(key_id) BETWEEN 1 AND 64),
    -- sha256 of the one-time download token. The token itself is never stored.
    token_hash    bytea       CHECK (octet_length(token_hash) = 32),
    expires_at    timestamptz,
    chunk_count   integer     CHECK (chunk_count >= 0),
    bytes         bigint      CHECK (bytes >= 0),
    error_code    text        CHECK (error_code ~ '^[a-z_]{3,32}$'),
    created_at    timestamptz NOT NULL DEFAULT now(),
    started_at    timestamptz,
    finished_at   timestamptz,
    downloaded_at timestamptz,
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    CONSTRAINT db_dumps_no_input_when_finished CHECK (
        status IN ('queued', 'running') OR sealed_input IS NULL)
);
CREATE INDEX db_dumps_project_idx ON db_dumps (project_id, created_at DESC);
CREATE INDEX db_dumps_user_idx    ON db_dumps (user_id, created_at DESC);
CREATE INDEX db_dumps_expiry_idx  ON db_dumps (expires_at) WHERE status IN ('ready', 'downloading');
-- One open dump per database.
CREATE UNIQUE INDEX db_dumps_one_open_per_database ON db_dumps (database_id)
    WHERE status IN ('queued', 'running', 'ready', 'downloading');

-- Ciphertext only, deleted within minutes. UNLOGGED: no WAL, emptied after a crash
-- (which is what we want). The system backup excludes this table's data.
CREATE UNLOGGED TABLE db_dump_chunks (
    dump_id     uuid    NOT NULL REFERENCES db_dumps (id) ON DELETE CASCADE,
    seq         integer NOT NULL CHECK (seq >= 0),
    sealed_body bytea   NOT NULL,
    PRIMARY KEY (dump_id, seq)
);
ALTER TABLE db_dump_chunks ALTER COLUMN sealed_body SET STORAGE EXTERNAL;

-- +goose Down
DROP TABLE db_dump_chunks;
DROP TABLE db_dumps;
DROP TABLE restore_requests;
DROP TABLE backups;
DROP TABLE project_backup_targets;
