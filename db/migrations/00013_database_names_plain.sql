-- +goose Up
-- databases.container_name and volume_name become plain columns, so that the
-- agent's database_rename job can give one database at a time the configured
-- names (a generated expression cannot differ per row). Existing values are kept.
--
-- A BEFORE INSERT trigger fills a NULL name from the id, using the family named
-- by the transaction-local setting modulo.db_name_prefix when the caller sets it
-- (the panel and the agent do, from DATABASE_NAME_PREFIX) and "modulo" when it
-- is not set.
--
-- The columns stay nullable, as the generated ones were (the trigger fills every
-- new row, and the code and the generated types read them as nullable text).
--
-- 'renaming' joins the statuses: the agent holds a database in it while
-- database_rename copies the data and switches the names.

ALTER TABLE databases
    ADD COLUMN container_name_plain text,
    ADD COLUMN volume_name_plain text;
UPDATE databases SET container_name_plain = container_name, volume_name_plain = volume_name;

ALTER TABLE databases DROP COLUMN container_name, DROP COLUMN volume_name;
ALTER TABLE databases RENAME COLUMN container_name_plain TO container_name;
ALTER TABLE databases RENAME COLUMN volume_name_plain TO volume_name;

-- +goose StatementBegin
CREATE FUNCTION databases_fill_names() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    prefix text := coalesce(nullif(current_setting('modulo.db_name_prefix', true), ''), 'modulo');
    short  text := right(replace(NEW.id::text, '-', ''), 8);
BEGIN
    IF prefix !~ '^[a-z][a-z0-9]{0,15}$' THEN
        RAISE EXCEPTION 'bad database name prefix' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.container_name IS NULL THEN NEW.container_name := prefix || '-db-' || short; END IF;
    IF NEW.volume_name IS NULL THEN NEW.volume_name := prefix || '-dbdata-' || short; END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER databases_fill_names BEFORE INSERT ON databases
    FOR EACH ROW EXECUTE FUNCTION databases_fill_names();

ALTER TABLE databases
    ADD CONSTRAINT databases_container_uk UNIQUE (container_name),
    ADD CONSTRAINT databases_volume_uk UNIQUE (volume_name);

ALTER TABLE databases DROP CONSTRAINT databases_status_check;
ALTER TABLE databases ADD CONSTRAINT databases_status_check
    CHECK (status IN ('creating', 'ready', 'restarting', 'error', 'deleting', 'renaming'));

-- +goose Down
-- Only while every database still has its default names: after a
-- database_rename the generated expression would lie about the real container.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM databases WHERE status = 'renaming') THEN
        RAISE EXCEPTION 'a database is being renamed; finish or retry it before rolling back';
    END IF;
    IF EXISTS (
        SELECT 1 FROM databases
        WHERE container_name <> 'modulo-db-' || right(replace(id::text, '-', ''), 8)
           OR volume_name <> 'modulo-dbdata-' || right(replace(id::text, '-', ''), 8)
    ) THEN
        RAISE EXCEPTION 'a database has a non-default name; moving back would hide its real container and volume';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE databases DROP CONSTRAINT databases_status_check;
ALTER TABLE databases ADD CONSTRAINT databases_status_check
    CHECK (status IN ('creating', 'ready', 'restarting', 'error', 'deleting'));

DROP TRIGGER databases_fill_names ON databases;
DROP FUNCTION databases_fill_names();

ALTER TABLE databases DROP COLUMN container_name, DROP COLUMN volume_name;
ALTER TABLE databases
    ADD COLUMN container_name text GENERATED ALWAYS AS ('modulo-db-' || right(replace(id::text, '-', ''), 8)) STORED,
    ADD COLUMN volume_name text GENERATED ALWAYS AS ('modulo-dbdata-' || right(replace(id::text, '-', ''), 8)) STORED;
ALTER TABLE databases
    ADD CONSTRAINT databases_container_uk UNIQUE (container_name),
    ADD CONSTRAINT databases_volume_uk UNIQUE (volume_name);
