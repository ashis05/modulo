-- +goose Up
-- A restore records the apps it stopped, so the startup
-- recovery pass starts exactly those and nothing else (an app the admin stopped
-- by hand stays stopped). Empty for every other kind of run.
ALTER TABLE release_runs ADD COLUMN apps_stopped uuid[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE release_runs DROP COLUMN apps_stopped;
