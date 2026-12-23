-- +goose Up
-- Backup of Modulo's own state (its database, the agent's
-- keys and the route files) to the platform admin's bucket, with two age keys.
--
-- Same rules as project_backup_targets: nothing here holds a plaintext secret
-- or a private key. The S3 credentials are sealed in the browser to the agent's
-- key; only the two age PUBLIC keys are stored. Error columns hold fixed codes.

-- One row (id = 1): the platform's single system backup target.
CREATE TABLE system_backup_settings (
    id                    smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    endpoint              text        NOT NULL CHECK (
        endpoint ~ '^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$'),
    bucket                text        NOT NULL CHECK (
        bucket ~ '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$' AND bucket !~ '\.\.'),
    region                text        NOT NULL DEFAULT 'auto' CHECK (region ~ '^[a-z0-9-]{1,32}$'),
    -- Every object key starts with this (the <P> of the object layout).
    prefix                text        NOT NULL DEFAULT 'modulo/' CHECK (
        prefix ~ '^[A-Za-z0-9._/-]{1,128}$' AND prefix LIKE '%/' AND prefix !~ '\.\.'
        AND prefix NOT LIKE '/%'),
    sealed_credentials    bytea       NOT NULL CHECK (octet_length(sealed_credentials) BETWEEN 49 AND 2048),
    key_id                text        NOT NULL CHECK (length(key_id) BETWEEN 1 AND 64),
    -- Encrypts the database dump and the route files.
    age_recipient_db      text        NOT NULL CHECK (age_recipient_db ~ '^age1[02-9ac-hj-np-z]{58}$'),
    -- Encrypts the key bundle. May equal age_recipient_db (the panel warns).
    age_recipient_keys    text        NOT NULL CHECK (age_recipient_keys ~ '^age1[02-9ac-hj-np-z]{58}$'),
    fingerprint_db        text        NOT NULL CHECK (fingerprint_db ~ '^[0-9a-f]{12}$'),
    fingerprint_keys      text        NOT NULL CHECK (fingerprint_keys ~ '^[0-9a-f]{12}$'),
    enabled               boolean     NOT NULL DEFAULT true,
    -- Bumped when the endpoint, bucket, prefix, credentials or either recipient
    -- change; a test result is stored only for the revision it ran against.
    config_rev            integer     NOT NULL DEFAULT 1 CHECK (config_rev >= 1),
    tested_at             timestamptz,
    test_ok               boolean,
    test_error_code       text        CHECK (test_error_code ~ '^[a-z_]{3,32}$'),
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    updated_by            uuid        REFERENCES users (id) ON DELETE SET NULL,
    CONSTRAINT system_backup_settings_test_shape CHECK (
        (test_ok IS NULL AND tested_at IS NULL AND test_error_code IS NULL)
        OR (test_ok IS NOT NULL AND tested_at IS NOT NULL))
);

-- One row per object attempted. A run makes three rows (db, keys, routes).
CREATE TABLE system_backups (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    kind              text        NOT NULL CHECK (kind IN ('db', 'keys', 'routes')),
    -- daily or weekly (a scheduled run), manual (run now). Retention keeps 7 daily, 4 weekly.
    schedule_kind     text        NOT NULL CHECK (schedule_kind IN ('daily', 'weekly', 'manual')),
    status            text        NOT NULL DEFAULT 'running'
                      CHECK (status IN ('running', 'done', 'failed', 'pruned')),
    -- One id per run, shared by its three rows.
    run_id            uuid        NOT NULL,
    object_key        text        CHECK (length(object_key) <= 1024),
    size_bytes        bigint      CHECK (size_bytes >= 0),
    sha256            bytea       CHECK (octet_length(sha256) = 32),
    recipient_fingerprint text    CHECK (recipient_fingerprint ~ '^[0-9a-f]{12}$'),
    error_code        text        CHECK (error_code ~ '^[a-z_]{3,32}$'),
    requested_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    finished_at       timestamptz,
    pruned_at         timestamptz,
    CONSTRAINT system_backups_done_has_object CHECK (
        status <> 'done' OR (object_key IS NOT NULL AND size_bytes IS NOT NULL AND sha256 IS NOT NULL))
);
CREATE INDEX system_backups_kind_idx ON system_backups (kind, created_at DESC);
CREATE INDEX system_backups_run_idx  ON system_backups (run_id);

-- +goose Down
DROP TABLE system_backups;
DROP TABLE system_backup_settings;
