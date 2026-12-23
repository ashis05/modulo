-- +goose Up
-- Deployments and their logs, env vars (sealed), the
-- agent's public key, per-app health and runtime settings, and the project
-- subnet index used for the fixed network pool.

-- Lets env_vars carry (app_id, project_id) as one foreign key, so a row can
-- never name an app from a different project (enforced here, not in the UI).
ALTER TABLE apps ADD CONSTRAINT apps_id_project_uk UNIQUE (id, project_id);

ALTER TABLE apps
    -- Null means a TCP check against the app port.
    ADD COLUMN health_path            text    CHECK (health_path IS NULL OR (health_path LIKE '/%' AND length(health_path) < 200)),
    ADD COLUMN health_timeout_seconds integer NOT NULL DEFAULT 60 CHECK (health_timeout_seconds BETWEEN 10 AND 300),
    ADD COLUMN read_only_rootfs       boolean NOT NULL DEFAULT true,
    -- The panel sets 'deleting' and queues delete_app; the agent deletes the row.
    ADD COLUMN status                 text    NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'deleting'));

-- The agent assigns the lowest free index at a project's first deploy. It maps
-- to the subnet 10.200.<index>.0/24. Freed (set to null) when the network goes.
ALTER TABLE projects
    ADD COLUMN subnet_index integer UNIQUE CHECK (subnet_index BETWEEN 1 AND 254);

-- Set by the retention job so the UI can disable Promote on a pruned image.
ALTER TABLE builds ADD COLUMN image_pruned_at timestamptz;

CREATE TABLE deployments (
    id                   uuid PRIMARY KEY DEFAULT uuidv7(),
    app_id               uuid        NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    -- NO ACTION (checked at the end of the statement) rather than RESTRICT, so
    -- deleting an app can cascade to builds and deployments in one statement.
    build_id             uuid        NOT NULL REFERENCES builds (id) ON DELETE NO ACTION,
    trigger              text        NOT NULL CHECK (trigger IN ('push', 'manual', 'redeploy', 'rollback')),
    status               text        NOT NULL DEFAULT 'queued'
                         CHECK (status IN ('queued', 'deploying', 'live', 'superseded', 'failed', 'cancelled')),
    -- Copied from the build, so Promote works even if the build row changes.
    image_ref            text        NOT NULL,
    commit_sha           text,
    commit_message       text,
    container_name       text,
    container_id         text,
    error                text,
    -- Set by the GitHub notifier.
    github_deployment_id bigint,
    -- Null for push-triggered deployments.
    requested_by         uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at           timestamptz NOT NULL DEFAULT now(),
    started_at           timestamptz,
    live_at              timestamptz,
    finished_at          timestamptz
);
CREATE INDEX deployments_app_created_idx ON deployments (app_id, created_at DESC);
CREATE INDEX deployments_build_idx ON deployments (build_id);
-- An app can never have two live deployments.
CREATE UNIQUE INDEX deployments_one_live_idx ON deployments (app_id) WHERE status = 'live';

ALTER TABLE apps
    ADD COLUMN current_deployment_id uuid
        REFERENCES deployments (id) ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED;

-- Like build_log_lines. The agent sends pg_notify('deploy_logs', deployment_id)
-- from the log sink (there is no trigger, same as build logs).
CREATE TABLE deployment_log_lines (
    deployment_id uuid        NOT NULL REFERENCES deployments (id) ON DELETE CASCADE,
    seq           integer     NOT NULL,
    ts            timestamptz NOT NULL,
    line          text        NOT NULL,
    PRIMARY KEY (deployment_id, seq)
);
CREATE INDEX deployment_log_lines_ts_idx ON deployment_log_lines (ts);

-- Sealed (libsodium sealed box) values only. No column can hold plaintext.
CREATE TABLE env_vars (
    id           uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id   uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    -- Null means the whole project.
    app_id       uuid,
    key          text        NOT NULL CHECK (
        key ~ '^[A-Za-z_][A-Za-z0-9_]*$' AND length(key) <= 128
        AND key NOT IN ('PORT', 'HOSTNAME')
    ),
    sealed_value bytea       NOT NULL,
    -- Which agent key sealed it, for rotation later.
    key_id       text        NOT NULL,
    created_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    -- An app-level row's project is its app's project. With app_id null the
    -- check is skipped (MATCH SIMPLE).
    FOREIGN KEY (app_id, project_id) REFERENCES apps (id, project_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX env_vars_project_key_uk ON env_vars (project_id, key) WHERE app_id IS NULL;
CREATE UNIQUE INDEX env_vars_app_key_uk ON env_vars (app_id, key) WHERE app_id IS NOT NULL;

-- The agent upserts its public key at startup; the panel only reads it.
CREATE TABLE platform_keys (
    name       text PRIMARY KEY,
    key_id     text        NOT NULL,
    public_key bytea       NOT NULL CHECK (octet_length(public_key) = 32),
    created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE platform_keys;
DROP TABLE env_vars;
DROP TABLE deployment_log_lines;
ALTER TABLE apps DROP COLUMN current_deployment_id;
DROP TABLE deployments;
ALTER TABLE builds DROP COLUMN image_pruned_at;
ALTER TABLE projects DROP COLUMN subnet_index;
ALTER TABLE apps
    DROP COLUMN status,
    DROP COLUMN read_only_rootfs,
    DROP COLUMN health_timeout_seconds,
    DROP COLUMN health_path;
ALTER TABLE apps DROP CONSTRAINT apps_id_project_uk;
