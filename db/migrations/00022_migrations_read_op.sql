-- +goose Up
-- The applied-migration reader rides the database browser's request
-- table (same sealed input, same per-request result key, same one-shot result).
-- It is a read, so db_requests_mode_matches_op needs no change.
ALTER TABLE db_requests DROP CONSTRAINT db_requests_op_check;
ALTER TABLE db_requests ADD CONSTRAINT db_requests_op_check CHECK (op IN (
    'pg.schema', 'pg.rows', 'pg.count', 'pg.query', 'pg.exec',
    'redis.scan', 'redis.key', 'redis.del', 'redis.expire', 'migrations.read'));

-- +goose Down
DELETE FROM db_requests WHERE op = 'migrations.read';
ALTER TABLE db_requests DROP CONSTRAINT db_requests_op_check;
ALTER TABLE db_requests ADD CONSTRAINT db_requests_op_check CHECK (op IN (
    'pg.schema', 'pg.rows', 'pg.count', 'pg.query', 'pg.exec',
    'redis.scan', 'redis.key', 'redis.del', 'redis.expire'));
