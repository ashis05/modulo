-- +goose Up
-- GitHub installations and repos, webhook deliveries,
-- apps, builds, build logs, job heartbeats and agent heartbeats.

CREATE TABLE github_installations (
    installation_id bigint PRIMARY KEY,
    account_login   text        NOT NULL,
    account_type    text        NOT NULL CHECK (account_type IN ('User', 'Organization')),
    suspended_at    timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE github_repos (
    -- GitHub's repo id, which survives renames.
    repo_id         bigint PRIMARY KEY,
    installation_id bigint      NOT NULL REFERENCES github_installations (installation_id) ON DELETE CASCADE,
    full_name       text        NOT NULL,
    private         boolean     NOT NULL,
    default_branch  text        NOT NULL,
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX github_repos_installation_idx ON github_repos (installation_id);
CREATE INDEX github_repos_full_name_idx ON github_repos (lower(full_name));

-- Raw webhook deliveries. delivery_id is the X-GitHub-Delivery header, so a
-- replay hits the primary key.
CREATE TABLE github_deliveries (
    delivery_id  uuid PRIMARY KEY,
    event        text        NOT NULL,
    received_at  timestamptz NOT NULL DEFAULT now(),
    payload      jsonb       NOT NULL,
    processed_at timestamptz
);
CREATE INDEX github_deliveries_received_idx ON github_deliveries (received_at);

CREATE TABLE apps (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id        uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    -- Unique platform-wide: it becomes <slug>.example.com.
    slug              text        NOT NULL UNIQUE CHECK (
        slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' AND length(slug) <= 40 AND slug !~ '--'
        AND slug NOT IN ('edge', 'www', 'api')
    ),
    name              text        NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 80),
    repo_id           bigint      NOT NULL REFERENCES github_repos (repo_id) ON DELETE RESTRICT,
    production_branch text        NOT NULL CHECK (production_branch <> ''),
    root_dir          text        NOT NULL DEFAULT '.' CHECK (
        root_dir <> '' AND root_dir !~ '^/' AND root_dir !~ '(^|/)\.\.(/|$)'
    ),
    port              integer     NOT NULL DEFAULT 8080 CHECK (port BETWEEN 1 AND 65535),
    cpu_millis        integer     NOT NULL DEFAULT 500 CHECK (cpu_millis BETWEEN 100 AND 4000),
    memory_mb         integer     NOT NULL DEFAULT 256 CHECK (memory_mb BETWEEN 64 AND 4096),
    created_by        uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX apps_project_idx ON apps (project_id);
-- The push lookup.
CREATE INDEX apps_repo_branch_idx ON apps (repo_id, production_branch);

CREATE TABLE builds (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    app_id         uuid        NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    -- Null for "build latest" until the agent resolves the branch head.
    commit_sha     text        CHECK (commit_sha ~ '^[0-9a-f]{40}$'),
    commit_message text,
    trigger        text        NOT NULL CHECK (trigger IN ('push', 'manual')),
    status         text        NOT NULL DEFAULT 'queued'
                   CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled', 'timed_out')),
    mode           text        CHECK (mode IN ('dockerfile', 'railpack')),
    image_ref      text,
    error          text,
    -- Null for push builds.
    requested_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz,
    finished_at    timestamptz
);
CREATE INDEX builds_app_created_idx ON builds (app_id, created_at DESC);

CREATE TABLE build_log_lines (
    build_id uuid        NOT NULL REFERENCES builds (id) ON DELETE CASCADE,
    seq      integer     NOT NULL,
    ts       timestamptz NOT NULL,
    line     text        NOT NULL,
    PRIMARY KEY (build_id, seq)
);
CREATE INDEX build_log_lines_ts_idx ON build_log_lines (ts);

-- Job reaper and retry support.
ALTER TABLE jobs
    ADD COLUMN heartbeat_at timestamptz,
    ADD COLUMN max_attempts integer NOT NULL DEFAULT 3 CHECK (max_attempts >= 1);
CREATE INDEX jobs_heartbeat_idx ON jobs (heartbeat_at) WHERE status = 'running';
CREATE INDEX jobs_queued_type_idx ON jobs (type) WHERE status = 'queued';

CREATE TABLE agent_heartbeats (
    agent_id       text PRIMARY KEY,
    version        text,
    started_at     timestamptz NOT NULL DEFAULT now(),
    last_seen_at   timestamptz NOT NULL DEFAULT now(),
    running_builds integer     NOT NULL DEFAULT 0
);

-- Wake the agent as soon as a job is queued.
-- +goose StatementBegin
CREATE FUNCTION notify_jobs() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('jobs', NEW.id::text);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER jobs_notify AFTER INSERT ON jobs
    FOR EACH ROW EXECUTE FUNCTION notify_jobs();

-- +goose Down
DROP TRIGGER jobs_notify ON jobs;
DROP FUNCTION notify_jobs();
DROP TABLE agent_heartbeats;
DROP INDEX jobs_queued_type_idx;
DROP INDEX jobs_heartbeat_idx;
ALTER TABLE jobs DROP COLUMN max_attempts, DROP COLUMN heartbeat_at;
DROP TABLE build_log_lines;
DROP TABLE builds;
DROP TABLE apps;
DROP TABLE github_deliveries;
DROP TABLE github_repos;
DROP TABLE github_installations;
