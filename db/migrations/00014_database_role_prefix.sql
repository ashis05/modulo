-- +goose Up
-- The roles inside every user database (<prefix>_admin, <prefix>_ro,
-- <prefix>_rw, and <prefix>_health for Redis) are named from this column, so the
-- agent can rename them one database at a time (database_rename).

ALTER TABLE databases
    ADD COLUMN role_prefix text NOT NULL DEFAULT 'modulo'
    CONSTRAINT databases_role_prefix_check CHECK (role_prefix ~ '^[a-z][a-z0-9]{0,15}$');

-- A new row takes the family named by the transaction-local setting
-- modulo.db_role_prefix when the caller sets one (the panel and the agent do,
-- from DATABASE_ROLE_PREFIX); without it the column default applies, so every
-- other caller is unchanged.
-- +goose StatementBegin
CREATE FUNCTION databases_fill_role_prefix() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    p text := nullif(current_setting('modulo.db_role_prefix', true), '');
BEGIN
    IF p IS NOT NULL THEN NEW.role_prefix := p; END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER databases_fill_role_prefix BEFORE INSERT ON databases
    FOR EACH ROW EXECUTE FUNCTION databases_fill_role_prefix();

-- +goose Down
-- Only while every database still has the default roles.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM databases WHERE role_prefix <> 'modulo') THEN
        RAISE EXCEPTION 'a database has non-default roles; moving back would hide them';
    END IF;
END
$$;
-- +goose StatementEnd
DROP TRIGGER databases_fill_role_prefix ON databases;
DROP FUNCTION databases_fill_role_prefix();
ALTER TABLE databases DROP COLUMN role_prefix;
