-- +goose Up
-- The MODULO_ prefix is reserved for user env keys, and "modulo" / "modulo-"
-- become reserved slugs. The CHECKs from 00002, 00003 and 00005 are replaced,
-- never edited. Each new CHECK is added NOT VALID and then validated, so a
-- hostile existing row fails this migration loudly instead of being skipped.

ALTER TABLE env_vars DROP CONSTRAINT env_vars_key_check;
ALTER TABLE env_vars ADD CONSTRAINT env_vars_key_check CHECK (
    key ~ '^[A-Za-z_][A-Za-z0-9_]*$' AND length(key) <= 128
    AND key NOT LIKE 'MODULO\_%' AND key NOT IN ('PORT', 'HOSTNAME')
) NOT VALID;
ALTER TABLE env_vars VALIDATE CONSTRAINT env_vars_key_check;

ALTER TABLE database_links DROP CONSTRAINT database_links_env_key_check;
ALTER TABLE database_links ADD CONSTRAINT database_links_env_key_check CHECK (
    env_key ~ '^[A-Za-z_][A-Za-z0-9_]*$' AND length(env_key) <= 128
    AND env_key NOT LIKE 'MODULO\_%' AND env_key NOT IN ('PORT', 'HOSTNAME')
) NOT VALID;
ALTER TABLE database_links VALIDATE CONSTRAINT database_links_env_key_check;

ALTER TABLE apps DROP CONSTRAINT apps_slug_check;
ALTER TABLE apps ADD CONSTRAINT apps_slug_check CHECK (
    slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' AND length(slug) <= 40 AND slug !~ '--'
    AND slug NOT IN ('modulo', 'edge', 'www', 'api')
) NOT VALID;
ALTER TABLE apps VALIDATE CONSTRAINT apps_slug_check;

ALTER TABLE databases DROP CONSTRAINT databases_slug_check;
ALTER TABLE databases ADD CONSTRAINT databases_slug_check CHECK (
    slug ~ '^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$' AND slug !~ '--'
    AND slug NOT LIKE 'modulo-%'
) NOT VALID;
ALTER TABLE databases VALIDATE CONSTRAINT databases_slug_check;

-- +goose Down
-- Back to the 00002, 00003 and 00005 definitions (looser, so no row can fail).
ALTER TABLE databases DROP CONSTRAINT databases_slug_check;
ALTER TABLE databases ADD CONSTRAINT databases_slug_check CHECK (
    slug ~ '^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$' AND slug !~ '--'
);

ALTER TABLE apps DROP CONSTRAINT apps_slug_check;
ALTER TABLE apps ADD CONSTRAINT apps_slug_check CHECK (
    slug ~ '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' AND length(slug) <= 40 AND slug !~ '--'
    AND slug NOT IN ('edge', 'www', 'api')
);

ALTER TABLE database_links DROP CONSTRAINT database_links_env_key_check;
ALTER TABLE database_links ADD CONSTRAINT database_links_env_key_check CHECK (
    env_key ~ '^[A-Za-z_][A-Za-z0-9_]*$' AND length(env_key) <= 128
    AND env_key NOT IN ('PORT', 'HOSTNAME')
);

ALTER TABLE env_vars DROP CONSTRAINT env_vars_key_check;
ALTER TABLE env_vars ADD CONSTRAINT env_vars_key_check CHECK (
    key ~ '^[A-Za-z_][A-Za-z0-9_]*$' AND length(key) <= 128
    AND key NOT IN ('PORT', 'HOSTNAME')
);
