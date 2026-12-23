-- +goose Up
-- Why a delete that needed a final backup was refused (a fixed code).
ALTER TABLE databases ADD COLUMN delete_blocked_code text
    CHECK (delete_blocked_code ~ '^[a-z_]{3,32}$');

-- +goose Down
ALTER TABLE databases DROP COLUMN delete_blocked_code;
