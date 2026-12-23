-- +goose Up
-- Platform roles: exactly two, admin and member. The role
-- an allow rule hands out at first sign-in. Stored on users.is_platform_admin.
-- Admin only through a named person (login or email), never a whole domain,
-- and never on a block rule.
ALTER TABLE access_rules
    ADD COLUMN role text NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member'));
ALTER TABLE access_rules
    ADD CONSTRAINT access_rules_admin_role_check CHECK (
        role = 'member' OR (kind = 'allow' AND match_type IN ('github_login', 'email'))
    );

-- +goose Down
ALTER TABLE access_rules DROP CONSTRAINT access_rules_admin_role_check;
ALTER TABLE access_rules DROP COLUMN role;
