-- +goose Up
-- Primary custom domain and the default-address redirect.
--
-- domains.is_primary marks the one custom domain an app's default address
-- (<slug>.<APP_DOMAIN>) redirects to. At most one per app (partial unique
-- index). Only a verified (active), non-wildcard domain can be primary: the
-- CHECK refuses anything else, and the trigger clears the flag the moment a
-- domain leaves 'active' (failed, removing), so the agent never has a primary
-- that is not verified. A deleted domain takes its flag with the row.
--
-- apps.redirect_to_primary is the per-app switch. It defaults to true: setting
-- a primary is the opt-in, and the redirect is what people expect from it. With
-- no primary the flag does nothing. Existing apps have no primary, so this
-- migration changes no route.

ALTER TABLE domains ADD COLUMN is_primary boolean NOT NULL DEFAULT false;

ALTER TABLE domains ADD CONSTRAINT domains_primary_verified
    CHECK (NOT is_primary OR (status = 'active' AND hostname NOT LIKE '*.%'));

CREATE UNIQUE INDEX domains_one_primary_per_app ON domains (app_id) WHERE is_primary;

-- +goose StatementBegin
CREATE FUNCTION domains_clear_primary() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.is_primary AND NEW.status <> 'active' THEN
        NEW.is_primary := false;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER domains_clear_primary BEFORE UPDATE OF status ON domains
    FOR EACH ROW EXECUTE FUNCTION domains_clear_primary();

ALTER TABLE apps ADD COLUMN redirect_to_primary boolean NOT NULL DEFAULT true;

-- +goose Down
ALTER TABLE apps DROP COLUMN redirect_to_primary;
DROP TRIGGER domains_clear_primary ON domains;
DROP FUNCTION domains_clear_primary();
DROP INDEX domains_one_primary_per_app;
ALTER TABLE domains DROP CONSTRAINT domains_primary_verified;
ALTER TABLE domains DROP COLUMN is_primary;
