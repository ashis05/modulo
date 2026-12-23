-- +goose Up
-- Replay protection that does not trust an unsigned header.
-- X-GitHub-Delivery is not covered by the HMAC, so a captured signed push body can be
-- re-sent with a new delivery id. The panel now also stores the SHA-256 of the raw body
-- of a push delivery (after the signature check) and this unique index makes a second
-- delivery of the same bytes a duplicate, atomically.
--
-- Additive: a nullable column and a unique index (NULLs never collide), so the old panel
-- and agent keep working against it. Only push deliveries carry a hash; other events can
-- legitimately repeat identical bodies. Rows are pruned with the rest of the delivery
-- (30 days), so the hash protects for as long as the delivery is kept.
ALTER TABLE github_deliveries
    ADD COLUMN body_sha256 text CHECK (body_sha256 ~ '^[0-9a-f]{64}$');
CREATE UNIQUE INDEX github_deliveries_body_sha256_uk ON github_deliveries (body_sha256);

-- +goose Down
DROP INDEX github_deliveries_body_sha256_uk;
ALTER TABLE github_deliveries DROP COLUMN body_sha256;
