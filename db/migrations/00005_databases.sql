-- +goose Up
-- Managed databases (Postgres, Redis), their links to apps, the
-- database browser's request tables, and (separable) desktop access logins and windows.
-- The agent generates and seals every password; the panel only inserts rows.
-- Container and volume names come from the row id, never from the slug, so a
-- reused slug can never mount an old volume.

CREATE TABLE databases (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    -- RESTRICT: a project with databases cannot be deleted (data loss).
    project_id      uuid        NOT NULL REFERENCES projects (id) ON DELETE RESTRICT,
    -- DNS alias on proj_<id> and the name people see. Unique within the project.
    slug            text        NOT NULL CHECK (
        slug ~ '^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$' AND slug !~ '--'
    ),
    kind            text        NOT NULL CHECK (kind IN ('postgres', 'redis')),
    -- Major version only. The offered set lives in code (contracts/databases.go).
    version         text        NOT NULL CHECK (version ~ '^[0-9]{1,2}$'),
    status          text        NOT NULL DEFAULT 'creating'
                    CHECK (status IN ('creating', 'ready', 'restarting', 'error', 'deleting')),
    -- Live container health, reported by the agent.
    health          text        CHECK (health IN ('healthy', 'unhealthy', 'starting', 'stopped', 'missing')),
    health_at       timestamptz,
    error           text,
    container_name  text        GENERATED ALWAYS AS ('modulo-db-' || right(replace(id::text, '-', ''), 8)) STORED,
    volume_name     text        GENERATED ALWAYS AS ('modulo-dbdata-' || right(replace(id::text, '-', ''), 8)) STORED,
    -- Digest-pinned image, recorded at creation so a recreate uses the same one.
    image_ref       text,
    -- Sealed boxes (same scheme as env vars, key_id names the agent key). Written by the
    -- agent in ONE compare-and-set before any container exists. Write-only: no
    -- column, route or log returns them. app = DATABASE_URL user,
    -- ro / rw = the database browser's roles (<prefix>_ro, <prefix>_rw).
    sealed_password     bytea,
    sealed_ro_password  bytea,
    sealed_rw_password  bytea,
    -- Redis only: the password of the <prefix>_admin user, used by docker exec (REDISCLI_AUTH in the exec env, never argv).
    sealed_admin_password bytea,
    key_id              text,
    -- Limits, set from defaults at creation; changing them is admin-only (later).
    memory_mb       integer     NOT NULL CHECK (memory_mb BETWEEN 64 AND 2048),
    cpu_millis      integer     NOT NULL CHECK (cpu_millis BETWEEN 100 AND 2000),
    disk_quota_mb   integer     NOT NULL CHECK (disk_quota_mb BETWEEN 128 AND 10240),
    -- Written by the usage job.
    volume_bytes    bigint      CHECK (volume_bytes >= 0),
    volume_at       timestamptz,
    over_quota      boolean     NOT NULL DEFAULT false,
    -- SOFT guard, set at 120% of quota (Postgres only). The agent also refuses
    -- browser writes and new write logins while it is true. Sessions can still
    -- override default_transaction_read_only, so this is not a hard limit.
    read_only_guard boolean     NOT NULL DEFAULT false,
    created_via     text        NOT NULL DEFAULT 'panel' CHECK (created_via IN ('panel', 'modulo_yml')),
    -- Informational; deleting the app never touches the database.
    source_app_id   uuid        REFERENCES apps (id) ON DELETE SET NULL,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT databases_project_slug_uk UNIQUE (project_id, slug),
    CONSTRAINT databases_id_project_uk   UNIQUE (id, project_id),
    CONSTRAINT databases_container_uk    UNIQUE (container_name),
    CONSTRAINT databases_volume_uk       UNIQUE (volume_name),
    -- A running database always has its secrets and image. (creating, error and
    -- deleting may not: a failed create can happen before sealing.)
    CONSTRAINT databases_live_has_secrets CHECK (
        status NOT IN ('ready', 'restarting') OR (
            sealed_password IS NOT NULL AND sealed_ro_password IS NOT NULL
            AND sealed_rw_password IS NOT NULL AND key_id IS NOT NULL AND image_ref IS NOT NULL
            AND (kind = 'postgres' OR sealed_admin_password IS NOT NULL))
    )
);
CREATE INDEX databases_project_idx ON databases (project_id);
CREATE INDEX databases_open_idx ON databases (status) WHERE status IN ('creating', 'restarting', 'deleting');

-- Platform budgets (10 GB for database volumes) and abuse
-- limits. One advisory lock serialises inserts. Rows in every status count: a
-- 'deleting' row still owns a volume until the agent finishes.
-- +goose StatementBegin
CREATE FUNCTION databases_limits() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(6001);
    IF (SELECT count(*) FROM databases WHERE project_id = NEW.project_id) >= 4 THEN
        RAISE EXCEPTION 'database limit per project reached' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT count(*) FROM databases) >= 12 THEN
        RAISE EXCEPTION 'database limit on this platform reached' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT coalesce(sum(disk_quota_mb), 0) FROM databases) + NEW.disk_quota_mb > 10240 THEN
        RAISE EXCEPTION 'database disk budget exhausted' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT coalesce(sum(memory_mb), 0) FROM databases) + NEW.memory_mb > 4096 THEN
        RAISE EXCEPTION 'database memory budget exhausted' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER databases_limits BEFORE INSERT ON databases
    FOR EACH ROW EXECUTE FUNCTION databases_limits();

-- Which app gets which database, under which variable name. Per-app links, not
-- project-wide env vars.
CREATE TABLE database_links (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    database_id uuid        NOT NULL,
    app_id      uuid        NOT NULL,
    project_id  uuid        NOT NULL,
    env_key     text        NOT NULL CHECK (
        env_key ~ '^[A-Za-z_][A-Za-z0-9_]*$' AND length(env_key) <= 128
        AND env_key NOT IN ('PORT', 'HOSTNAME')
    ),
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    -- Touched when the link changes; the UI shows "needs redeploy" when the
    -- app's live deployment started before this.
    updated_at  timestamptz NOT NULL DEFAULT now(),
    -- Same project on both sides, enforced here.
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (app_id, project_id)      REFERENCES apps (id, project_id)      ON DELETE CASCADE,
    CONSTRAINT database_links_app_key_uk UNIQUE (app_id, env_key),
    CONSTRAINT database_links_app_db_uk  UNIQUE (app_id, database_id)
);
CREATE INDEX database_links_db_idx ON database_links (database_id);

-- A link's variable name and an env var row must never share a name for the
-- same app (project-level rows reach every app of the project). Checked from
-- both sides, so neither the panel nor the agent can create the clash.
-- +goose StatementBegin
CREATE FUNCTION database_links_vs_env() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Both triggers take this per-project lock before checking, so two
    -- concurrent transactions (one link, one env var) cannot both pass.
    PERFORM pg_advisory_xact_lock(hashtextextended('modulo:link-env:' || NEW.project_id::text, 0));
    IF EXISTS (
        SELECT 1 FROM env_vars e
        WHERE e.project_id = NEW.project_id AND e.key = NEW.env_key
          AND (e.app_id IS NULL OR e.app_id = NEW.app_id)
    ) THEN
        RAISE EXCEPTION 'an env var named % already exists', NEW.env_key USING ERRCODE = 'unique_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER database_links_vs_env BEFORE INSERT OR UPDATE OF env_key, app_id ON database_links
    FOR EACH ROW EXECUTE FUNCTION database_links_vs_env();

-- +goose StatementBegin
CREATE FUNCTION env_vars_vs_links() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('modulo:link-env:' || NEW.project_id::text, 0));
    IF EXISTS (
        SELECT 1 FROM database_links l
        WHERE l.project_id = NEW.project_id AND l.env_key = NEW.key
          AND (NEW.app_id IS NULL OR l.app_id = NEW.app_id)
    ) THEN
        RAISE EXCEPTION '% is set by a linked database', NEW.key USING ERRCODE = 'unique_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER env_vars_vs_links BEFORE INSERT OR UPDATE OF key, app_id ON env_vars
    FOR EACH ROW EXECUTE FUNCTION env_vars_vs_links();

-- Database browser: one row per request. No SQL, values or row data here:
-- the input is sealed to the agent, the result is sealed to a per-request key
-- the panel holds in memory. Metadata only (counts, codes) is kept 30 days.
CREATE TABLE db_requests (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id       uuid        NOT NULL,
    database_id      uuid        NOT NULL,
    user_id          uuid        REFERENCES users (id) ON DELETE SET NULL,
    op               text        NOT NULL CHECK (op IN (
        'pg.schema', 'pg.rows', 'pg.count', 'pg.query', 'pg.exec',
        'redis.scan', 'redis.key', 'redis.del', 'redis.expire')),
    mode             text        NOT NULL CHECK (mode IN ('read', 'write')),
    status           text        NOT NULL DEFAULT 'queued'
                     CHECK (status IN ('queued', 'running', 'done', 'failed', 'cancelled', 'refused')),
    cancel_requested boolean     NOT NULL DEFAULT false,
    sealed_input     bytea,      -- nulled by the agent as soon as it has opened it; a sweep nulls leftovers after 10 min
    key_id           text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    finished_at      timestamptz,
    -- Fixed codes only, never an error message: timeout, busy, refused, forbidden,
    -- interrupted, db_unreachable, needs_confirm, bad_request, bad_value, too_large,
    -- read_only_guard, or sqlstate:XXXXX
    error_code       text        CHECK (error_code ~ '^([a-z_]{3,24}|sqlstate:[0-9A-Z]{5})$'),
    row_count        integer,
    bytes            integer,
    ms               integer,
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    CONSTRAINT db_requests_mode_matches_op CHECK (
        (mode = 'write') = (op IN ('pg.exec', 'redis.del', 'redis.expire')))
);
CREATE INDEX db_requests_user_open_idx ON db_requests (user_id) WHERE status IN ('queued', 'running');
CREATE INDEX db_requests_created_idx   ON db_requests (created_at);

-- The encrypted answer, delivered once and deleted. Hard expiry 2 minutes.
CREATE TABLE db_results (
    request_id  uuid PRIMARY KEY REFERENCES db_requests (id) ON DELETE CASCADE,
    sealed_body bytea       NOT NULL,
    expires_at  timestamptz NOT NULL
);
CREATE INDEX db_results_expiry_idx ON db_results (expires_at);

-- DESKTOP-BEGIN (separable: delete this block and its Down lines to drop desktop access)
-- gateway_label is the one-label hostname dbg-<10 hex>.example.com (one label so
-- Cloudflare's Universal SSL covers it). Apps may never use the dbg- prefix, so a
-- gateway hostname can never equal an app hostname.
ALTER TABLE databases ADD COLUMN gateway_label text NOT NULL
    DEFAULT ('dbg-' || left(replace(gen_random_uuid()::text, '-', ''), 10))
    CONSTRAINT databases_gateway_label_fmt CHECK (gateway_label ~ '^dbg-[0-9a-f]{10}$')
    CONSTRAINT databases_gateway_label_uk UNIQUE;
ALTER TABLE apps ADD CONSTRAINT apps_slug_not_gateway CHECK (slug NOT LIKE 'dbg-%');

-- A user's persistent personal login on one database: a Postgres role or Redis
-- user that stays disabled except during an access window. The password is the
-- user's, kept in their desktop tool; Modulo keeps only a verifier sealed to the
-- agent (a SCRAM-SHA-256 verifier for Postgres, a SHA-256 hash for Redis), which
-- the browser generated. The verifier is needed to recreate a Redis user after a
-- Redis restart. Never a password.
CREATE TABLE db_logins (
    id                  uuid PRIMARY KEY DEFAULT uuidv7(),
    database_id         uuid        NOT NULL,
    project_id          uuid        NOT NULL,
    -- A deleted user's login row cascades away; the orphan sweep drops the role.
    user_id             uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    access              text        NOT NULL CHECK (access IN ('read', 'write')),
    -- ix_<LAST 12 hex digits of the user id>: one role per (user, database). The
    -- last 12, never the first 12: a uuidv7 starts with a timestamp, so two users
    -- created in the same few milliseconds can share their first 12 digits.
    role_name           text        NOT NULL CHECK (role_name ~ '^ix_[0-9a-f]{12}$'),
    status              text        NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'ready', 'failed', 'revoked')),
    sealed_verifier     bytea,
    key_id              text,
    error               text,
    created_at          timestamptz NOT NULL DEFAULT now(),
    password_changed_at timestamptz NOT NULL DEFAULT now(),
    revoked_at          timestamptz,
    revoked_reason      text        CHECK (revoked_reason IN
        ('user', 'admin', 'role_lost', 'blocked', 'db_deleted', 'orphan_sweep')),
    revoked_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    CONSTRAINT db_logins_id_db_uk UNIQUE (id, database_id),
    -- A live login has a verifier; a revoked one has none (scrubbed).
    CONSTRAINT db_logins_verifier CHECK (
        (status = 'revoked' AND sealed_verifier IS NULL) OR (status <> 'revoked' AND sealed_verifier IS NOT NULL))
);
-- One non-revoked login per user per database.
CREATE UNIQUE INDEX db_logins_live_uk ON db_logins (database_id, user_id) WHERE status <> 'revoked';

-- An access window: while it is open the login works. At most 24 hours.
CREATE TABLE db_access_windows (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    login_id    uuid        NOT NULL,
    database_id uuid        NOT NULL,
    status      text        NOT NULL DEFAULT 'requested'
                CHECK (status IN ('requested', 'open', 'failed', 'closed')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    opened_at   timestamptz,
    closed_at   timestamptz,
    closed_reason text      CHECK (closed_reason IN
        ('user', 'admin', 'expired', 'role_lost', 'blocked', 'db_deleted', 'replaced')),
    closed_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    error       text,
    FOREIGN KEY (login_id, database_id) REFERENCES db_logins (id, database_id) ON DELETE CASCADE,
    CONSTRAINT db_access_windows_max_24h CHECK (expires_at > created_at AND expires_at <= created_at + interval '24 hours')
);
-- One open or requested window per login (a new one replaces the old).
CREATE UNIQUE INDEX db_access_windows_live_uk ON db_access_windows (login_id) WHERE status IN ('requested', 'open');
CREATE INDEX db_access_windows_expiry_idx ON db_access_windows (expires_at) WHERE status IN ('requested', 'open');
-- DESKTOP-END

-- +goose Down
-- DESKTOP-BEGIN
DROP TABLE db_access_windows;
DROP TABLE db_logins;
ALTER TABLE databases DROP COLUMN gateway_label;
ALTER TABLE apps DROP CONSTRAINT apps_slug_not_gateway;
-- DESKTOP-END
DROP TABLE db_results;
DROP TABLE db_requests;
DROP TRIGGER env_vars_vs_links ON env_vars;
DROP FUNCTION env_vars_vs_links();
DROP TRIGGER database_links_vs_env ON database_links;
DROP FUNCTION database_links_vs_env();
DROP TABLE database_links;
DROP TRIGGER databases_limits ON databases;
DROP FUNCTION databases_limits();
DROP TABLE databases;
