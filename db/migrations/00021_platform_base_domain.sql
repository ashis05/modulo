-- +goose Up
-- The platform domain was hard-coded in migration 00004's CHECK. It now lives
-- in one row the agent writes from APP_DOMAIN at startup, before it serves, and
-- a trigger enforces the same rule against that row: a custom domain can never
-- be the platform domain or under it. No row means no custom domain can be
-- added (fail closed), so a missing APP_DOMAIN cannot open the rule.
CREATE TABLE platform_settings (
    id          boolean PRIMARY KEY DEFAULT true,
    base_domain text NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT platform_settings_one_row CHECK (id),
    CONSTRAINT platform_settings_base_domain_syntax CHECK (
        length(base_domain) BETWEEN 1 AND 253
        AND base_domain ~ '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'
    )
);

ALTER TABLE domains DROP CONSTRAINT IF EXISTS domains_not_base_domain; -- IF EXISTS: a down with no stored domain leaves none to restore

-- A custom hostname must not equal the base domain or sit under it, wildcards
-- included ('*.<base>' ends in '.<base>'). Runs on insert and whenever the
-- hostname changes; other updates (status, retries) never touch it.
-- +goose StatementBegin
CREATE FUNCTION domains_base_domain_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    base text;
BEGIN
    SELECT base_domain INTO base FROM platform_settings;
    IF base IS NULL THEN
        RAISE EXCEPTION 'domains_not_base_domain: the platform base domain is not set yet'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'domains_not_base_domain';
    END IF;
    IF lower(NEW.hostname) = base OR right(lower(NEW.hostname), length(base) + 1) = '.' || base THEN
        RAISE EXCEPTION 'domains_not_base_domain: a custom domain cannot be the platform domain or under it'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'domains_not_base_domain';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER domains_base_domain_guard BEFORE INSERT OR UPDATE OF hostname ON domains
    FOR EACH ROW EXECUTE FUNCTION domains_base_domain_guard();

-- Setting or changing the base domain must not strand a custom domain on it.
-- +goose StatementBegin
CREATE FUNCTION platform_settings_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM domains
        WHERE lower(hostname) = NEW.base_domain
           OR right(lower(hostname), length(NEW.base_domain) + 1) = '.' || NEW.base_domain
    ) THEN
        RAISE EXCEPTION 'platform_settings: a custom domain already sits on %', NEW.base_domain
            USING ERRCODE = 'check_violation';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER platform_settings_guard BEFORE INSERT OR UPDATE ON platform_settings
    FOR EACH ROW EXECUTE FUNCTION platform_settings_guard();

-- +goose Down
-- Put the CHECK back for whatever base domain is stored (migration 00004 no
-- longer names one). With no row stored, the old rule has nothing to say.
-- +goose StatementBegin
DO $$
DECLARE
    base text;
BEGIN
    SELECT base_domain INTO base FROM platform_settings;
    IF base IS NOT NULL THEN
        EXECUTE format(
            'ALTER TABLE domains ADD CONSTRAINT domains_not_base_domain CHECK (hostname <> %L AND hostname NOT LIKE %L)',
            base, '%.' || base);
    END IF;
END
$$;
-- +goose StatementEnd
DROP TRIGGER platform_settings_guard ON platform_settings;
DROP FUNCTION platform_settings_guard();
DROP TRIGGER domains_base_domain_guard ON domains;
DROP FUNCTION domains_base_domain_guard();
DROP TABLE platform_settings;
