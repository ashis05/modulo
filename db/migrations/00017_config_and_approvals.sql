-- +goose Up
-- A connected repo's modulo.yml (config_sources), and requests that
-- wait for a project admin to approve them (change_requests).
--
-- Delete rules this file keeps: deleting a project, app, user, deployment, repo
-- or config source is never blocked by these tables. Where a composite foreign
-- key uses ON DELETE SET NULL, only the nullable reference column is nulled
-- (column list), never project_id, and every CHECK stays satisfiable after the
-- SET NULL (a trigger moves the dependent column first where a CHECK needs it).

-- A repo and branch whose modulo.yml feeds one project. One repo feeds one project.
CREATE TABLE config_sources (
    id               uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id       uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    repo_id          bigint      NOT NULL REFERENCES github_repos (repo_id) ON DELETE CASCADE,
    branch           text        NOT NULL CHECK (branch <> '' AND length(branch) <= 255),
    last_commit_sha  text        CHECK (last_commit_sha ~ '^[0-9a-f]{40}$'),
    last_synced_at   timestamptz,
    status           text        NOT NULL DEFAULT 'waiting'
                     CHECK (status IN ('waiting', 'ok', 'invalid', 'missing')),
    -- A JSON array of problem lines (names and numbers only, never secrets).
    problems         jsonb       NOT NULL DEFAULT '[]'::jsonb
                     CHECK (jsonb_typeof(problems) = 'array' AND jsonb_array_length(problems) <= 20),
    connected_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT config_sources_repo_uk         UNIQUE (repo_id),
    CONSTRAINT config_sources_id_project_uk   UNIQUE (id, project_id),
    CONSTRAINT config_sources_id_project_repo_uk UNIQUE (id, project_id, repo_id)
);
CREATE INDEX config_sources_project_idx ON config_sources (project_id);

-- Deployments get (id, app_id) so a request can point only at a deployment of its own app.
ALTER TABLE deployments ADD CONSTRAINT deployments_id_app_uk UNIQUE (id, app_id);

-- One thing waiting for, or past, a decision.
CREATE TABLE change_requests (
    id                   uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id           uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    kind                 text        NOT NULL CHECK (kind IN ('push', 'build', 'redeploy', 'rollback')),
    status               text        NOT NULL DEFAULT 'pending'
                         CHECK (status IN ('pending', 'applying', 'applied', 'rejected', 'superseded', 'failed')),
    -- Null for a push. Same project, enforced by the composite key below.
    app_id               uuid,
    -- Push only.
    repo_id              bigint      REFERENCES github_repos (repo_id) ON DELETE CASCADE,
    branch               text        CHECK (branch IS NULL OR (branch <> '' AND length(branch) <= 255)),
    config_source_id     uuid,
    commit_sha           text        CHECK (commit_sha ~ '^[0-9a-f]{40}$'),
    commit_message       text,
    -- Redeploy and rollback: the deployment to run again (of this same app).
    source_deployment_id uuid,
    -- Null for an unknown pusher.
    requested_by         uuid        REFERENCES users (id) ON DELETE SET NULL,
    pusher_github_id     bigint,
    pusher_login         text        CHECK (pusher_login IS NULL OR length(pusher_login) <= 100),
    plan                 jsonb       NOT NULL DEFAULT '[]'::jsonb
                         CHECK (jsonb_typeof(plan) = 'array' AND jsonb_array_length(plan) <= 256),
    plan_hash            text        NOT NULL CHECK (plan_hash ~ '^[0-9a-f]{64}$'),
    decided_by           uuid        REFERENCES users (id) ON DELETE SET NULL,
    decided_at           timestamptz,
    -- Per removed app: delete or keep.
    decision_input       jsonb       NOT NULL DEFAULT '{}'::jsonb
                         CHECK (jsonb_typeof(decision_input) = 'object'),
    error                text,
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),

    -- A request is deleted with its app. A source or source deployment that goes
    -- away only nulls its own column.
    FOREIGN KEY (app_id, project_id) REFERENCES apps (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (config_source_id, project_id, repo_id)
        REFERENCES config_sources (id, project_id, repo_id) ON DELETE SET NULL (config_source_id),
    FOREIGN KEY (source_deployment_id, app_id)
        REFERENCES deployments (id, app_id) ON DELETE SET NULL (source_deployment_id),

    -- Each kind carries exactly its own columns.
    CONSTRAINT change_requests_kind_push CHECK (
        kind <> 'push' OR (
            app_id IS NULL AND repo_id IS NOT NULL AND branch IS NOT NULL AND commit_sha IS NOT NULL
            AND source_deployment_id IS NULL
        )
    ),
    CONSTRAINT change_requests_kind_app CHECK (
        kind = 'push' OR (
            app_id IS NOT NULL AND repo_id IS NULL AND branch IS NULL AND config_source_id IS NULL
            AND pusher_github_id IS NULL AND pusher_login IS NULL
        )
    ),
    CONSTRAINT change_requests_kind_source CHECK (
        kind NOT IN ('build', 'push') OR source_deployment_id IS NULL
    ),
    -- Redeploy and rollback name their deployment while they wait. After it is
    -- deleted the request has already been failed (trigger below), so this stays
    -- satisfiable when the deployment goes.
    CONSTRAINT change_requests_kind_redeploy CHECK (
        kind NOT IN ('redeploy', 'rollback') OR source_deployment_id IS NOT NULL
        OR status NOT IN ('pending', 'applying')
    ),
    CONSTRAINT change_requests_decided_at CHECK (
        status NOT IN ('applying', 'applied', 'rejected') OR decided_at IS NOT NULL
    ),
    CONSTRAINT change_requests_pending_undecided CHECK (status <> 'pending' OR decided_at IS NULL)
);
CREATE INDEX change_requests_project_status_idx ON change_requests (project_id, status, created_at);
CREATE INDEX change_requests_app_idx ON change_requests (app_id) WHERE app_id IS NOT NULL;
CREATE INDEX change_requests_source_idx ON change_requests (config_source_id) WHERE config_source_id IS NOT NULL;
CREATE INDEX change_requests_deployment_idx ON change_requests (source_deployment_id) WHERE source_deployment_id IS NOT NULL;
-- A newer push replaces the pending one, so there is at most one per repo and branch.
CREATE UNIQUE INDEX change_requests_one_pending_push
    ON change_requests (project_id, repo_id, branch) WHERE kind = 'push' AND status = 'pending';

-- If the deployment a waiting request was for is deleted, the request fails
-- (it cannot run), and the SET NULL then satisfies the CHECK above.
-- +goose StatementBegin
CREATE FUNCTION change_requests_source_gone() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status IN ('pending', 'applying') AND NEW.kind IN ('redeploy', 'rollback') THEN
        NEW.status := 'failed';
        NEW.error := 'the deployment this request was for no longer exists';
        NEW.updated_at := now();
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER change_requests_source_gone BEFORE UPDATE OF source_deployment_id ON change_requests
    FOR EACH ROW WHEN (NEW.source_deployment_id IS NULL AND OLD.source_deployment_id IS NOT NULL)
    EXECUTE FUNCTION change_requests_source_gone();

-- File ownership. Only keys the file wrote are in managed_fields. A source that
-- goes away frees its apps and links (their values stay).
ALTER TABLE apps
    ADD COLUMN config_source_id uuid,
    ADD COLUMN managed_fields   text[] NOT NULL DEFAULT '{}'
        CONSTRAINT apps_managed_fields_known CHECK (
            managed_fields <@ ARRAY['root', 'port', 'health', 'health_timeout', 'memory', 'cpu', 'read_only', 'databases']::text[]
        ),
    ADD CONSTRAINT apps_managed_needs_source CHECK (config_source_id IS NOT NULL OR managed_fields = '{}'),
    -- Same project and same repo as the source, enforced here.
    ADD CONSTRAINT apps_config_source_fk FOREIGN KEY (config_source_id, project_id, repo_id)
        REFERENCES config_sources (id, project_id, repo_id) ON DELETE SET NULL (config_source_id);
CREATE INDEX apps_config_source_idx ON apps (config_source_id) WHERE config_source_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION apps_clear_managed_fields() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.managed_fields := '{}';
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER apps_clear_managed_fields BEFORE UPDATE OF config_source_id ON apps
    FOR EACH ROW WHEN (NEW.config_source_id IS NULL AND NEW.managed_fields <> '{}')
    EXECUTE FUNCTION apps_clear_managed_fields();

ALTER TABLE database_links
    ADD COLUMN config_source_id uuid,
    ADD CONSTRAINT database_links_config_source_fk FOREIGN KEY (config_source_id, project_id)
        REFERENCES config_sources (id, project_id) ON DELETE SET NULL (config_source_id);
CREATE INDEX database_links_config_source_idx ON database_links (config_source_id) WHERE config_source_id IS NOT NULL;

-- Which request let a build or deployment happen. A request creates neither
-- until it is approved.
ALTER TABLE builds ADD COLUMN change_request_id uuid REFERENCES change_requests (id) ON DELETE SET NULL;
ALTER TABLE deployments ADD COLUMN change_request_id uuid REFERENCES change_requests (id) ON DELETE SET NULL;
CREATE INDEX builds_change_request_idx ON builds (change_request_id) WHERE change_request_id IS NOT NULL;
CREATE INDEX deployments_change_request_idx ON deployments (change_request_id) WHERE change_request_id IS NOT NULL;

-- +goose Down
DROP INDEX deployments_change_request_idx;
DROP INDEX builds_change_request_idx;
ALTER TABLE deployments DROP COLUMN change_request_id;
ALTER TABLE builds DROP COLUMN change_request_id;

DROP INDEX database_links_config_source_idx;
ALTER TABLE database_links
    DROP CONSTRAINT database_links_config_source_fk,
    DROP COLUMN config_source_id;

DROP TRIGGER apps_clear_managed_fields ON apps;
DROP FUNCTION apps_clear_managed_fields();
DROP INDEX apps_config_source_idx;
ALTER TABLE apps
    DROP CONSTRAINT apps_config_source_fk,
    DROP CONSTRAINT apps_managed_needs_source,
    DROP COLUMN managed_fields,
    DROP COLUMN config_source_id;

DROP TABLE change_requests;
DROP FUNCTION change_requests_source_gone();
ALTER TABLE deployments DROP CONSTRAINT deployments_id_app_uk;
DROP TABLE config_sources;
