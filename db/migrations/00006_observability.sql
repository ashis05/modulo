-- +goose Up
-- Observability. Crash facts, the request tables behind runtime logs
-- and metrics (history and live tail), and one row of platform numbers.
--
-- Targets: an observability request or crash fact belongs to exactly ONE of an
-- app or a managed database (CHECK), each with a composite foreign key to its
-- project, so a mismatch is impossible and deleting the target deletes its rows.
--
-- Nothing here holds log text except app_runtime_events.last_lines (the last 20
-- redacted lines of a crash, 4 KB at most, nulled after 30 days by the sweeper).
-- A request's input (including the search text) is sealed to the agent's key and
-- its answer is sealed to a per-request key the panel keeps in memory, like the
-- database browser.

-- Crash facts for apps and databases. Metadata, plus a short redacted tail.
CREATE TABLE app_runtime_events (
    id             bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    project_id     uuid        NOT NULL,
    app_id         uuid,
    database_id    uuid,
    -- No FK: the deployment may be gone. An id only. Null for databases.
    deployment_id  uuid,
    container_name text        NOT NULL CHECK (length(container_name) <= 80),
    kind           text        NOT NULL CHECK (kind IN ('exit', 'oom', 'restart_loop', 'missed')),
    exit_code      integer,
    oom_killed     boolean     NOT NULL DEFAULT false,
    restart_count  integer     NOT NULL DEFAULT 0 CHECK (restart_count >= 0),
    uptime_seconds integer     CHECK (uptime_seconds >= 0),
    occurred_at    timestamptz NOT NULL,
    -- Redacted, at most 20 lines. Nulled after 30 days (matches Loki's retention).
    last_lines     text        CHECK (octet_length(last_lines) <= 4096),
    created_at     timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (app_id, project_id)      REFERENCES apps (id, project_id)      ON DELETE CASCADE,
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    CONSTRAINT app_runtime_events_one_target CHECK ((app_id IS NOT NULL) <> (database_id IS NOT NULL))
);
CREATE INDEX app_runtime_events_app_idx ON app_runtime_events (app_id, occurred_at DESC) WHERE app_id IS NOT NULL;
CREATE INDEX app_runtime_events_db_idx  ON app_runtime_events (database_id, occurred_at DESC) WHERE database_id IS NOT NULL;
CREATE INDEX app_runtime_events_age_idx ON app_runtime_events (occurred_at);

-- Keep the newest 200 rows per target.
-- +goose StatementBegin
CREATE FUNCTION app_runtime_events_trim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.app_id IS NOT NULL THEN
        DELETE FROM app_runtime_events WHERE id IN (
            SELECT id FROM app_runtime_events WHERE app_id = NEW.app_id ORDER BY id DESC OFFSET 200);
    ELSE
        DELETE FROM app_runtime_events WHERE id IN (
            SELECT id FROM app_runtime_events WHERE database_id = NEW.database_id ORDER BY id DESC OFFSET 200);
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER app_runtime_events_trim AFTER INSERT ON app_runtime_events
    FOR EACH ROW EXECUTE FUNCTION app_runtime_events_trim();

-- One row per history query, metrics query or live tail. No search text, range or
-- cursor here: all input is in sealed_input (nulled by the agent once it has
-- opened it, and by the sweeper after 10 minutes). Metadata is kept 30 days.
CREATE TABLE obs_requests (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id       uuid        NOT NULL,
    app_id           uuid,
    database_id      uuid,
    user_id          uuid        REFERENCES users (id) ON DELETE SET NULL,
    kind             text        NOT NULL CHECK (kind IN ('logs', 'metrics', 'tail')),
    status           text        NOT NULL DEFAULT 'queued'
                     CHECK (status IN ('queued', 'running', 'done', 'failed', 'cancelled', 'refused', 'ended')),
    cancel_requested boolean     NOT NULL DEFAULT false,
    sealed_input     bytea,
    key_id           text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    finished_at      timestamptz,
    -- Tails only: the panel bumps it every 10 s; the agent ends the tail 30 s after it stops.
    last_seen_at     timestamptz,
    -- Fixed codes only, never a message (see contracts/obs.go).
    error_code       text        CHECK (error_code ~ '^[a-z_]{3,24}$'),
    row_count        integer,
    bytes            integer,
    ms               integer,
    FOREIGN KEY (app_id, project_id)      REFERENCES apps (id, project_id)      ON DELETE CASCADE,
    FOREIGN KEY (database_id, project_id) REFERENCES databases (id, project_id) ON DELETE CASCADE,
    CONSTRAINT obs_requests_one_target CHECK ((app_id IS NOT NULL) <> (database_id IS NOT NULL))
);
-- Serves the open-queries-per-user cap (2 logs, 3 metrics) and the tail limit.
CREATE INDEX obs_requests_user_open_idx ON obs_requests (user_id, kind) WHERE status IN ('queued', 'running');
-- The cascades from apps and databases look requests up by these columns. Plain
-- (not partial) indexes, so the planner can always use them for the FK delete.
CREATE INDEX obs_requests_app_idx       ON obs_requests (app_id);
CREATE INDEX obs_requests_database_idx  ON obs_requests (database_id);
CREATE INDEX obs_requests_user_rate_idx ON obs_requests (user_id, created_at);
CREATE INDEX obs_requests_created_idx   ON obs_requests (created_at);
CREATE INDEX obs_requests_tail_open_idx ON obs_requests (app_id, database_id) WHERE kind = 'tail' AND status IN ('queued', 'running');

-- Live tail limits: 3 open per user, 5 per app or database, 10 in
-- total. One advisory lock serialises inserts, like databases_limits.
-- +goose StatementBegin
CREATE FUNCTION obs_tail_limits() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.kind <> 'tail' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(5002);
    IF NEW.user_id IS NOT NULL AND (SELECT count(*) FROM obs_requests
        WHERE kind = 'tail' AND status IN ('queued', 'running') AND user_id = NEW.user_id) >= 3 THEN
        RAISE EXCEPTION 'tail limit reached' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT count(*) FROM obs_requests
        WHERE kind = 'tail' AND status IN ('queued', 'running')
          AND app_id IS NOT DISTINCT FROM NEW.app_id AND database_id IS NOT DISTINCT FROM NEW.database_id) >= 5 THEN
        RAISE EXCEPTION 'tail limit reached' USING ERRCODE = 'check_violation';
    END IF;
    IF (SELECT count(*) FROM obs_requests WHERE kind = 'tail' AND status IN ('queued', 'running')) >= 10 THEN
        RAISE EXCEPTION 'tail limit reached' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER obs_tail_limits BEFORE INSERT ON obs_requests
    FOR EACH ROW EXECUTE FUNCTION obs_tail_limits();

-- The sealed answer. One row for a query (hard expiry 2 minutes); one row per
-- batch for a tail (60 seconds). The panel opens it with the key it holds in memory.
-- UNLOGGED: these are short-lived sealed batches, and losing them in a Postgres
-- crash is fine (the request then reads as gone and the user asks again; a tail
-- shows a gap). No WAL, no replication. It may reference obs_requests (logged),
-- never the other way round.
CREATE UNLOGGED TABLE obs_results (
    request_id  uuid        NOT NULL REFERENCES obs_requests (id) ON DELETE CASCADE,
    seq         integer     NOT NULL DEFAULT 0 CHECK (seq >= 0),
    sealed_body bytea       NOT NULL,
    expires_at  timestamptz NOT NULL,
    PRIMARY KEY (request_id, seq)
);
CREATE INDEX obs_results_expiry_idx ON obs_results (expires_at);

-- One row of host and Docker numbers, written by the agent every 5 minutes.
-- A column is null when its source was down; source_errors holds fixed codes.
CREATE TABLE platform_stats (
    id                   smallint    PRIMARY KEY CHECK (id = 1),
    sampled_at           timestamptz NOT NULL,
    disk_total_bytes     bigint      CHECK (disk_total_bytes >= 0),
    disk_free_bytes      bigint      CHECK (disk_free_bytes >= 0),
    images_bytes         bigint      CHECK (images_bytes >= 0),
    build_cache_bytes    bigint      CHECK (build_cache_bytes >= 0),
    volumes_bytes        bigint      CHECK (volumes_bytes >= 0),
    host_mem_total_bytes bigint      CHECK (host_mem_total_bytes >= 0),
    host_mem_avail_bytes bigint      CHECK (host_mem_avail_bytes >= 0),
    cpu_busy_pct         numeric(5, 2) CHECK (cpu_busy_pct BETWEEN 0 AND 100),
    load1                numeric(8, 2) CHECK (load1 >= 0),
    source_errors        text[]      NOT NULL DEFAULT '{}'
);

-- The agent's sweeper deletes finished observability jobs (query and tail jobs
-- only) after a day. Nothing references jobs, so this is a plain delete; this
-- partial index keeps it cheap (only the rows that can ever be swept).
CREATE INDEX jobs_obs_sweep_idx ON jobs (finished_at)
    WHERE type IN ('logs_query', 'metrics_query', 'logs_tail')
      AND status IN ('succeeded', 'failed', 'cancelled');

-- +goose Down
DROP INDEX jobs_obs_sweep_idx;
DROP TABLE platform_stats;
DROP TABLE obs_results;
DROP TRIGGER obs_tail_limits ON obs_requests;
DROP FUNCTION obs_tail_limits();
DROP TABLE obs_requests;
DROP TRIGGER app_runtime_events_trim ON app_runtime_events;
DROP FUNCTION app_runtime_events_trim();
DROP TABLE app_runtime_events;
