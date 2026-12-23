-- +goose Up
-- Custom domains. cf_accounts (Mode 2: a user's own
-- Cloudflare account, token sealed) and domains (Mode 1 "saas" and Mode 2
-- "account"). One hostname belongs to one app, platform-wide; it is enforced here.

CREATE TABLE cf_accounts (
    id                  uuid PRIMARY KEY DEFAULT uuidv7(),
    project_id          uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    name                text        NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    -- A Cloudflare account id is 32 hex characters. One account cannot be connected twice.
    account_id          text        NOT NULL CHECK (account_id ~ '^[0-9a-f]{32}$'),
    -- Sealed box (same scheme as env vars). Write-only: no code path returns it to the browser.
    sealed_api_token    bytea       NOT NULL,
    key_id              text        NOT NULL,
    status              text        NOT NULL DEFAULT 'connecting'
                        CHECK (status IN ('connecting', 'connected', 'error', 'disconnecting')),
    error               text,
    tunnel_id           text,
    tunnel_name         text,
    connector_container text,
    -- Names and ids only: [{"id": "...", "name": "example.com"}].
    zones               jsonb       NOT NULL DEFAULT '[]'::jsonb,
    created_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT cf_accounts_account_id_uk UNIQUE (account_id),
    -- Lets domains reference the pair, so a domain can only use its own project's account.
    CONSTRAINT cf_accounts_id_project_uk UNIQUE (id, project_id)
);
CREATE INDEX cf_accounts_project_idx ON cf_accounts (project_id);

CREATE TABLE domains (
    id                  uuid PRIMARY KEY DEFAULT uuidv7(),
    app_id              uuid        NOT NULL REFERENCES apps (id) ON DELETE CASCADE,
    project_id          uuid        NOT NULL,
    hostname            text        NOT NULL,
    mode                text        NOT NULL CHECK (mode IN ('saas', 'account')),
    cf_account_id       uuid,
    status              text        NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'active', 'failed', 'removing')),
    cf_hostname_id      text,       -- Mode 1
    cf_dns_record_id    text,       -- Mode 2
    cf_zone_id          text,
    -- Cloudflare's own strings, shown as they come.
    verification_status text,
    ssl_status          text,
    -- DNS records to show the user: [{"type","name","value"}], copied from the API. Not secret.
    records             jsonb       NOT NULL DEFAULT '[]'::jsonb,
    error               text,
    last_checked_at     timestamptz,
    deadline_at         timestamptz NOT NULL,
    activated_at        timestamptz,
    created_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),

    -- A domain's app must be in the domain's project, and so must its Cloudflare account.
    FOREIGN KEY (app_id, project_id) REFERENCES apps (id, project_id) ON DELETE CASCADE,
    FOREIGN KEY (cf_account_id, project_id) REFERENCES cf_accounts (id, project_id),

    -- One hostname, one app, on the whole platform. Case is closed off by the lower() CHECK.
    CONSTRAINT domains_hostname_uk UNIQUE (hostname),
    CONSTRAINT domains_hostname_lower CHECK (hostname = lower(hostname)),
    CONSTRAINT domains_hostname_length CHECK (length(hostname) BETWEEN 1 AND 253),
    CONSTRAINT domains_hostname_syntax CHECK (
        hostname ~ '^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'
        AND hostname !~ '^[0-9.]+$'
    ),
    -- Nothing equal to or under the platform domain, so a custom hostname can
    -- never equal an app's <slug>.example.com (apps.slug is unique) or a
    -- platform name such as modulo.example.com. The agent checks APP_DOMAIN equals this at startup.
    CONSTRAINT domains_not_base_domain CHECK (hostname <> 'example.com' AND hostname NOT LIKE '%.example.com'),
    -- Wildcards are Mode 2 only (Cloudflare for SaaS wildcards are Enterprise).
    CONSTRAINT domains_wildcard_mode CHECK (hostname NOT LIKE '*.%' OR mode = 'account'),
    CONSTRAINT domains_account_mode CHECK ((mode = 'account') = (cf_account_id IS NOT NULL))
);
CREATE INDEX domains_app_idx ON domains (app_id);
CREATE INDEX domains_open_idx ON domains (status) WHERE status IN ('pending', 'removing');
CREATE INDEX domains_cf_account_idx ON domains (cf_account_id) WHERE cf_account_id IS NOT NULL;

-- The Mode 1 cap: 50 Cloudflare for SaaS hostnames, well
-- inside the free 100. The advisory lock serialises concurrent inserts, so two
-- transactions cannot both see 49 and both insert. Rows in every status count:
-- a hostname being removed still exists at Cloudflare until the job finishes.
-- +goose StatementBegin
CREATE FUNCTION domains_saas_limit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.mode = 'saas' THEN
        PERFORM pg_advisory_xact_lock(5001);
        IF (SELECT count(*) FROM domains WHERE mode = 'saas') >= 50 THEN
            RAISE EXCEPTION 'saas hostname limit reached' USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER domains_saas_limit BEFORE INSERT ON domains
    FOR EACH ROW EXECUTE FUNCTION domains_saas_limit();

-- +goose Down
DROP TRIGGER domains_saas_limit ON domains;
DROP FUNCTION domains_saas_limit();
DROP TABLE domains;
DROP TABLE cf_accounts;
