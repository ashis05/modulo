-- +goose Up
-- The shape of a database's container and volume names: a configurable family,
-- then the kind, then 8 hex of the id.
ALTER TABLE databases
    ADD CONSTRAINT databases_container_name_check CHECK (container_name ~ '^[a-z][a-z0-9]{0,15}-db-[0-9a-f]{8}$'),
    ADD CONSTRAINT databases_volume_name_check CHECK (volume_name ~ '^[a-z][a-z0-9]{0,15}-dbdata-[0-9a-f]{8}$');

-- +goose Down
ALTER TABLE databases
    DROP CONSTRAINT databases_volume_name_check,
    DROP CONSTRAINT databases_container_name_check;
