-- +goose Up
-- Modulo schema, first migration.
--
-- SQL is the source of truth. The panel's Drizzle schema and the agent's
-- sqlc code are generated from the database this file builds.
--
-- Conventions:
--   * ids are uuid, defaulting to uuidv7() (Postgres 18+): time-ordered, so
--     indexes stay compact. Append-only logs (audit_log, jobs) use bigint
--     identity instead.
--   * timestamps are timestamptz.
--   * small fixed sets (roles, statuses) are text + CHECK, not enum types,
--     so adding a value later is a one-line migration.
--   * every foreign key states its ON DELETE rule.

-- ---------------------------------------------------------------------------
-- Better Auth tables. Field list taken from better-auth 1.7.29
-- (getAuthTables, with the GitHub provider), written in snake_case. Better
-- Auth never creates or alters tables; the mapping lives in the panel.
-- ---------------------------------------------------------------------------

CREATE TABLE users (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    name              text        NOT NULL,
    email             text        NOT NULL UNIQUE,
    email_verified    boolean     NOT NULL DEFAULT false,
    -- Better Auth's "image": the GitHub avatar URL.
    image             text,
    -- Modulo's own columns, written by the sign-in hook. They start
    -- null because Better Auth inserts the row before the hook runs.
    github_id         bigint      UNIQUE,
    login             text,
    is_platform_admin boolean     NOT NULL DEFAULT false,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);
-- Logins aren't unique over time (a renamed login can be taken by someone
-- else), so github_id is the identity and login is only indexed.
CREATE INDEX users_login_idx ON users (lower(login));

CREATE TABLE sessions (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token       text        NOT NULL UNIQUE,
    expires_at  timestamptz NOT NULL,
    ip_address  text,
    user_agent  text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sessions_user_id_idx ON sessions (user_id);

CREATE TABLE accounts (
    id                       uuid PRIMARY KEY DEFAULT uuidv7(),
    user_id                  uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- provider_id is "github"; account_id is the GitHub user id.
    provider_id              text        NOT NULL,
    account_id               text        NOT NULL,
    -- GitHub user tokens. Never logged, never sent to the browser.
    access_token             text,
    refresh_token            text,
    id_token                 text,
    access_token_expires_at  timestamptz,
    refresh_token_expires_at timestamptz,
    scope                    text,
    -- Unused (GitHub sign-in only), kept because Better Auth expects it.
    password                 text,
    created_at               timestamptz NOT NULL DEFAULT now(),
    updated_at               timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider_id, account_id)
);
CREATE INDEX accounts_user_id_idx ON accounts (user_id);

CREATE TABLE verifications (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    identifier  text        NOT NULL,
    value       text        NOT NULL,
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX verifications_identifier_idx ON verifications (identifier);

-- ---------------------------------------------------------------------------
-- Access gate
-- ---------------------------------------------------------------------------

-- Verified emails as GitHub reports them, replaced at every sign-in. The
-- gate matches access_rules against these.
CREATE TABLE user_emails (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    email      text        NOT NULL,
    verified   boolean     NOT NULL,
    synced_at  timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX user_emails_user_email_key ON user_emails (user_id, lower(email));

CREATE TABLE access_rules (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    kind        text        NOT NULL CHECK (kind IN ('allow', 'block')),
    match_type  text        NOT NULL CHECK (match_type IN ('github_login', 'email', 'email_domain')),
    -- Stored lowercase. A domain has no "@"; an email has exactly one.
    value       text        NOT NULL CHECK (
        value = lower(value) AND value <> '' AND (
            (match_type = 'github_login' AND value !~ '[@\s]')
         OR (match_type = 'email'        AND value ~ '^[^@\s]+@[^@\s]+$')
         OR (match_type = 'email_domain' AND value ~ '^[^@\s]+\.[^@\s]+$')
        )
    ),
    note        text,
    -- null = created by the system (the admin bootstrap from the environment).
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (kind, match_type, value)
);

-- ---------------------------------------------------------------------------
-- Projects and roles
-- ---------------------------------------------------------------------------

CREATE TABLE projects (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    -- DNS-label style: lowercase letters, digits, single hyphens inside.
    slug        text        NOT NULL UNIQUE CHECK (
        slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' AND length(slug) <= 40 AND slug !~ '--'
    ),
    name        text        NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 80),
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE memberships (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id  uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role        text        NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'viewer')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, user_id)
);
CREATE INDEX memberships_user_id_idx ON memberships (user_id);

CREATE TABLE project_invites (
    id            uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id    uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    github_login  text        NOT NULL CHECK (github_login = lower(github_login) AND github_login <> ''),
    role          text        NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'viewer')),
    invited_by    uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    accepted_at   timestamptz,
    revoked_at    timestamptz,
    CHECK (accepted_at IS NULL OR revoked_at IS NULL)
);
-- One pending invite per login per project.
CREATE UNIQUE INDEX project_invites_pending_key
    ON project_invites (project_id, github_login)
    WHERE accepted_at IS NULL AND revoked_at IS NULL;
CREATE INDEX project_invites_login_idx ON project_invites (github_login)
    WHERE accepted_at IS NULL AND revoked_at IS NULL;

-- ---------------------------------------------------------------------------
-- Audit log and job queue
-- ---------------------------------------------------------------------------

CREATE TABLE audit_log (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Both survive deletion of the user or project, so history stays.
    actor_id    uuid        REFERENCES users (id) ON DELETE SET NULL,
    project_id  uuid        REFERENCES projects (id) ON DELETE SET NULL,
    action      text        NOT NULL,
    target      text,
    metadata    jsonb       NOT NULL DEFAULT '{}'::jsonb,
    ts          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_ts_idx ON audit_log (ts DESC);
CREATE INDEX audit_log_project_ts_idx ON audit_log (project_id, ts DESC);

-- The panel inserts rows; the agent claims and runs them.
CREATE TABLE jobs (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    type          text        NOT NULL,
    payload       jsonb       NOT NULL DEFAULT '{}'::jsonb,
    -- Who asked and for which project, so the agent can re-check the role
    -- before running the job.
    project_id    uuid        REFERENCES projects (id) ON DELETE CASCADE,
    requested_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    status        text        NOT NULL DEFAULT 'queued'
                  CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    attempts      integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    locked_by     text,
    locked_at     timestamptz,
    run_after     timestamptz NOT NULL DEFAULT now(),
    error         text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz
);
-- The agent's claim query: oldest runnable queued job.
CREATE INDEX jobs_queued_idx ON jobs (run_after, id) WHERE status = 'queued';
CREATE INDEX jobs_project_idx ON jobs (project_id, created_at DESC);

-- +goose Down
DROP TABLE jobs;
DROP TABLE audit_log;
DROP TABLE project_invites;
DROP TABLE memberships;
DROP TABLE projects;
DROP TABLE access_rules;
DROP TABLE user_emails;
DROP TABLE verifications;
DROP TABLE accounts;
DROP TABLE sessions;
DROP TABLE users;
