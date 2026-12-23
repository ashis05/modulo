-- +goose Up
-- Crates, project storage on Garage. In the database a crate is a
-- "bucket" (SDKs expect S3 terms); "crate" is the name people see.
-- The agent generates and seals every key; the panel only inserts rows.
-- The Garage bucket name comes from the row id (s3_name), never from the slug
-- alone, so a reused slug can never reach old data.

CREATE TABLE buckets (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    -- RESTRICT: a project with crates cannot be deleted (data loss).
    project_id      uuid        NOT NULL REFERENCES projects (id) ON DELETE RESTRICT,
    -- The name people see. Unique within the project. Same shape as a database slug.
    slug            text        NOT NULL CHECK (
        slug ~ '^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$' AND slug !~ '--'
        AND slug NOT LIKE 'modulo-%'
    ),
    status          text        NOT NULL DEFAULT 'creating'
                    CHECK (status IN ('creating', 'ready', 'error', 'deleting')),
    error           text,
    -- The bucket's one global alias in Garage.
    s3_name         text        GENERATED ALWAYS AS (slug || '-' || right(replace(id::text, '-', ''), 8)) STORED,
    -- Enforced by Garage (maxSize), mirrored here. Approximate: concurrent writes can overshoot.
    quota_mb        integer     NOT NULL DEFAULT 5120 CHECK (quota_mb BETWEEN 100 AND 10240),
    -- NULL means no cap; the agent sets 1,000,000 at creation.
    max_objects     integer     CHECK (max_objects BETWEEN 1 AND 1000000),
    -- Written by the usage job.
    bytes_used      bigint      CHECK (bytes_used >= 0),
    objects_used    bigint      CHECK (objects_used >= 0),
    -- Bytes of unfinished multipart uploads (not counted in bytes_used by Garage).
    unfinished_bytes bigint     CHECK (unfinished_bytes >= 0),
    usage_at        timestamptz,
    over_quota      boolean     NOT NULL DEFAULT false,
    -- The crate's browse key. Sealed box (same scheme as env vars, key_id names the agent
    -- key), written by the agent in ONE compare-and-set before the key exists in
    -- Garage. Write-only: no column, route or log returns it.
    -- garage_key_id is the public part of the Garage key, not a secret.
    sealed_browse_secret bytea,
    key_id          text,
    garage_key_id   text,
    created_via     text        NOT NULL DEFAULT 'panel' CHECK (created_via IN ('panel', 'modulo_yml')),
    -- Informational; deleting the app never touches the crate.
    source_app_id   uuid        REFERENCES apps (id) ON DELETE SET NULL,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT buckets_project_slug_uk UNIQUE (project_id, slug),
    CONSTRAINT buckets_id_project_uk   UNIQUE (id, project_id),
    CONSTRAINT buckets_s3_name_uk      UNIQUE (s3_name),
    -- A ready crate always has its browse key. (creating, error and deleting may
    -- not: a failed create can happen before sealing.)
    CONSTRAINT buckets_ready_has_secrets CHECK (
        status <> 'ready' OR (sealed_browse_secret IS NOT NULL AND key_id IS NOT NULL AND garage_key_id IS NOT NULL)
    )
);
CREATE INDEX buckets_project_idx ON buckets (project_id);
CREATE INDEX buckets_open_idx ON buckets (status) WHERE status IN ('creating', 'deleting');

-- Limits: 5 crates per project, 12 on the platform, quotas summing to at most
-- 25 GB. One advisory lock serialises inserts. Rows in
-- every status count: a 'deleting' row still owns data until the agent finishes.
-- +goose StatementBegin
CREATE FUNCTION buckets_limits() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(6002);
    IF (SELECT count(*) FROM buckets WHERE project_id = NEW.project_id) >= 5 THEN
        RAISE EXCEPTION 'crate limit per project reached' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT count(*) FROM buckets) >= 12 THEN
        RAISE EXCEPTION 'crate limit on this platform reached' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT coalesce(sum(quota_mb), 0) FROM buckets) + NEW.quota_mb > 25600 THEN
        RAISE EXCEPTION 'crate storage budget exhausted' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER buckets_limits BEFORE INSERT ON buckets
    FOR EACH ROW EXECUTE FUNCTION buckets_limits();

-- A quota change passes the same budget check. A decrease is always allowed, so
-- an owner can free budget even if the total is somehow over.
-- +goose StatementBegin
CREATE FUNCTION buckets_quota_budget() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.quota_mb <= OLD.quota_mb THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(6002);
    IF (SELECT coalesce(sum(quota_mb), 0) FROM buckets WHERE id <> NEW.id) + NEW.quota_mb > 25600 THEN
        RAISE EXCEPTION 'crate storage budget exhausted' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER buckets_quota_budget BEFORE UPDATE OF quota_mb ON buckets
    FOR EACH ROW EXECUTE FUNCTION buckets_quota_budget();

-- Which app gets which crate, under which variable prefix. Each link has its own
-- Garage key, allowed on that one bucket only. The six variables an app receives
-- are <prefix>ENDPOINT, REGION, BUCKET, ACCESS_KEY_ID, SECRET_ACCESS_KEY and
-- FORCE_PATH_STYLE (contracts/crates.go keeps the list).
CREATE TABLE bucket_links (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    bucket_id       uuid        NOT NULL,
    app_id          uuid        NOT NULL,
    project_id      uuid        NOT NULL,
    env_prefix      text        NOT NULL DEFAULT 'S3_' CHECK (
        env_prefix ~ '^[A-Z][A-Z0-9_]{0,24}_$'
        AND env_prefix NOT LIKE 'MODULO\_%'
    ),
    status          text        NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'ready', 'revoking', 'failed')),
    -- This link's own key. The secret is a sealed box, written by the agent
    -- before the key exists in Garage. Write-only.
    garage_key_id   text,
    sealed_secret   bytea,
    key_id          text,
    -- After a rotation: the old Garage key, deleted when the redeploy is live or after 1 hour.
    retiring_key_id text,
    rotated_at      timestamptz,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    -- Touched when the link changes; the UI shows "needs redeploy" when the
    -- app's live deployment started before this.
    updated_at      timestamptz NOT NULL DEFAULT now(),
    -- Same project on both sides, enforced here.
    FOREIGN KEY (bucket_id, project_id) REFERENCES buckets (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (app_id, project_id)    REFERENCES apps (id, project_id)    ON DELETE CASCADE,
    CONSTRAINT bucket_links_app_bucket_uk UNIQUE (app_id, bucket_id),
    CONSTRAINT bucket_links_app_prefix_uk UNIQUE (app_id, env_prefix),
    CONSTRAINT bucket_links_ready_has_secrets CHECK (
        status <> 'ready' OR (garage_key_id IS NOT NULL AND sealed_secret IS NOT NULL AND key_id IS NOT NULL)
    )
);
CREATE INDEX bucket_links_bucket_idx ON bucket_links (bucket_id);

-- At most 20 links in a project.
-- +goose StatementBegin
CREATE FUNCTION bucket_links_limits() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('modulo:crate-links:' || NEW.project_id::text, 0));
    IF (SELECT count(*) FROM bucket_links WHERE project_id = NEW.project_id) >= 20 THEN
        RAISE EXCEPTION 'crate link limit per project reached' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER bucket_links_limits BEFORE INSERT ON bucket_links
    FOR EACH ROW EXECUTE FUNCTION bucket_links_limits();

-- The six names a link creates must never equal an env var of the app (project
-- level rows reach every app) or a database link's variable. Checked from every
-- side (here, env_vars, database_links), under the same per-project lock the
-- database triggers take, so concurrent transactions cannot both pass.
-- +goose StatementBegin
CREATE FUNCTION bucket_links_vs_env() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    clash text;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('modulo:link-env:' || NEW.project_id::text, 0));
    SELECT NEW.env_prefix || s INTO clash
    FROM unnest(ARRAY['ENDPOINT', 'REGION', 'BUCKET', 'ACCESS_KEY_ID', 'SECRET_ACCESS_KEY', 'FORCE_PATH_STYLE']) AS s
    WHERE EXISTS (
        SELECT 1 FROM env_vars e
        WHERE e.project_id = NEW.project_id AND e.key = NEW.env_prefix || s
          AND (e.app_id IS NULL OR e.app_id = NEW.app_id)
    ) OR EXISTS (
        SELECT 1 FROM database_links d
        WHERE d.app_id = NEW.app_id AND d.env_key = NEW.env_prefix || s
    )
    LIMIT 1;
    IF clash IS NOT NULL THEN
        RAISE EXCEPTION 'an env var named % already exists', clash USING ERRCODE = 'unique_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER bucket_links_vs_env BEFORE INSERT OR UPDATE OF env_prefix, app_id ON bucket_links
    FOR EACH ROW EXECUTE FUNCTION bucket_links_vs_env();

-- +goose StatementBegin
CREATE FUNCTION env_vars_vs_bucket_links() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('modulo:link-env:' || NEW.project_id::text, 0));
    IF EXISTS (
        SELECT 1 FROM bucket_links l
        CROSS JOIN unnest(ARRAY['ENDPOINT', 'REGION', 'BUCKET', 'ACCESS_KEY_ID', 'SECRET_ACCESS_KEY', 'FORCE_PATH_STYLE']) AS s
        WHERE l.project_id = NEW.project_id AND l.env_prefix || s = NEW.key
          AND (NEW.app_id IS NULL OR l.app_id = NEW.app_id)
    ) THEN
        RAISE EXCEPTION '% is set by a linked crate', NEW.key USING ERRCODE = 'unique_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER env_vars_vs_bucket_links BEFORE INSERT OR UPDATE OF key, app_id ON env_vars
    FOR EACH ROW EXECUTE FUNCTION env_vars_vs_bucket_links();

-- The third side: a database link's variable must not equal a name a crate link
-- of the same app creates. Same function as 00005 plus that check.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION database_links_vs_env() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('modulo:link-env:' || NEW.project_id::text, 0));
    IF EXISTS (
        SELECT 1 FROM env_vars e
        WHERE e.project_id = NEW.project_id AND e.key = NEW.env_key
          AND (e.app_id IS NULL OR e.app_id = NEW.app_id)
    ) THEN
        RAISE EXCEPTION 'an env var named % already exists', NEW.env_key USING ERRCODE = 'unique_violation';
    END IF;
    IF EXISTS (
        SELECT 1 FROM bucket_links l
        CROSS JOIN unnest(ARRAY['ENDPOINT', 'REGION', 'BUCKET', 'ACCESS_KEY_ID', 'SECRET_ACCESS_KEY', 'FORCE_PATH_STYLE']) AS s
        WHERE l.app_id = NEW.app_id AND l.env_prefix || s = NEW.env_key
    ) THEN
        RAISE EXCEPTION 'an env var named % already exists', NEW.env_key USING ERRCODE = 'unique_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- Crate browser: one row per request. No key names, values or file bytes here:
-- the input is sealed to the agent, the result is sealed to a per-request key the
-- panel holds in memory. Metadata only (counts, codes) is kept 30 days.
CREATE TABLE crate_requests (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id       uuid        NOT NULL,
    bucket_id        uuid        NOT NULL,
    user_id          uuid        REFERENCES users (id) ON DELETE SET NULL,
    op               text        NOT NULL CHECK (op IN (
        'list', 'head', 'search', 'mkdir', 'delete', 'download', 'preview',
        'upload', 'upload_part', 'upload_begin', 'upload_complete', 'upload_abort')),
    mode             text        NOT NULL CHECK (mode IN ('read', 'write')),
    status           text        NOT NULL DEFAULT 'queued'
                     CHECK (status IN ('queued', 'running', 'done', 'failed', 'cancelled', 'refused')),
    cancel_requested boolean     NOT NULL DEFAULT false,
    sealed_input     bytea,      -- nulled by the agent as soon as it has opened it; a sweep nulls leftovers after 10 min
    key_id           text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    finished_at      timestamptz,
    -- Fixed codes only, never an error message: quota_exceeded, garage_unavailable,
    -- not_ready, too_large, bad_key, forbidden, refused, timeout, busy, bad_request, ...
    error_code       text        CHECK (error_code ~ '^[a-z_]{3,24}$'),
    row_count        integer,
    bytes            bigint,
    ms               integer,
    FOREIGN KEY (bucket_id, project_id) REFERENCES buckets (id, project_id) ON DELETE CASCADE,
    CONSTRAINT crate_requests_mode_matches_op CHECK (
        (mode = 'write') = (op IN ('mkdir', 'delete', 'upload', 'upload_part', 'upload_begin', 'upload_complete', 'upload_abort')))
);
CREATE INDEX crate_requests_user_open_idx ON crate_requests (user_id) WHERE status IN ('queued', 'running');
CREATE INDEX crate_requests_created_idx   ON crate_requests (created_at);

-- The encrypted answer, delivered once and deleted. Hard expiry 2 minutes.
CREATE TABLE crate_results (
    request_id  uuid PRIMARY KEY REFERENCES crate_requests (id) ON DELETE CASCADE,
    sealed_body bytea       NOT NULL,
    expires_at  timestamptz NOT NULL
);
CREATE INDEX crate_results_expiry_idx ON crate_results (expires_at);

-- The file may now own the app's crates list. The Go list (contracts.ManagedFields)
-- and the panel's list must stay equal to this one (a test checks).
ALTER TABLE apps DROP CONSTRAINT apps_managed_fields_known;
ALTER TABLE apps ADD CONSTRAINT apps_managed_fields_known CHECK (
    managed_fields <@ ARRAY['root', 'port', 'health', 'health_timeout', 'memory', 'cpu', 'read_only', 'databases',
                            'release', 'release_timeout', 'rollback', 'crates']::text[]);

-- "s3" is the platform's storage hostname (s3.<base domain>), so no app may take
-- it (a hostname belongs to exactly one app). The CHECK is added NOT VALID and validated, so an existing app
-- named s3 fails this migration loudly instead of being skipped.
ALTER TABLE apps DROP CONSTRAINT apps_slug_check;
ALTER TABLE apps ADD CONSTRAINT apps_slug_check CHECK (
    slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' AND length(slug) <= 40 AND slug !~ '--'
    AND slug NOT IN ('modulo', 'edge', 'www', 'api', 's3')
) NOT VALID;
ALTER TABLE apps VALIDATE CONSTRAINT apps_slug_check;

-- +goose Down
ALTER TABLE apps DROP CONSTRAINT apps_slug_check;
ALTER TABLE apps ADD CONSTRAINT apps_slug_check CHECK (
    slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' AND length(slug) <= 40 AND slug !~ '--'
    AND slug NOT IN ('modulo', 'edge', 'www', 'api')
);

-- The old list rejects the new name, so take it out of existing rows first. A
-- file-owned field that is freed keeps its value, as a freed field does.
UPDATE apps SET managed_fields = array_remove(managed_fields, 'crates') WHERE 'crates' = ANY (managed_fields);
ALTER TABLE apps DROP CONSTRAINT apps_managed_fields_known;
ALTER TABLE apps ADD CONSTRAINT apps_managed_fields_known CHECK (
    managed_fields <@ ARRAY['root', 'port', 'health', 'health_timeout', 'memory', 'cpu', 'read_only', 'databases',
                            'release', 'release_timeout', 'rollback']::text[]);

DROP TABLE crate_results;
DROP TABLE crate_requests;

-- Back to the 00005 body.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION database_links_vs_env() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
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

DROP TRIGGER env_vars_vs_bucket_links ON env_vars;
DROP FUNCTION env_vars_vs_bucket_links();
DROP TRIGGER bucket_links_vs_env ON bucket_links;
DROP FUNCTION bucket_links_vs_env();
DROP TRIGGER bucket_links_limits ON bucket_links;
DROP FUNCTION bucket_links_limits();
DROP TABLE bucket_links;
DROP TRIGGER buckets_quota_budget ON buckets;
DROP FUNCTION buckets_quota_budget();
DROP TRIGGER buckets_limits ON buckets;
DROP FUNCTION buckets_limits();
DROP TABLE buckets;
