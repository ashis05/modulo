import { sql } from "drizzle-orm";
import { z } from "zod";
import { audit } from "./audit";
import type { DB, Tx } from "./db";

// Platform roles: exactly two. Stored as
// users.is_platform_admin (member = false, admin = true).
export const platformRole = z.enum(["admin", "member"]);
export type PlatformRole = z.infer<typeof platformRole>;

export const setRoleInput = z.object({ role: platformRole });

const fromFlag = (isAdmin: boolean): PlatformRole => (isAdmin ? "admin" : "member");

// First sign-in only: the highest role among the allow rules that match this
// user wins. Existing users are never changed by a rule added later; their
// role changes go through setPlatformRole. Runs inside the sign-in transaction.
export async function applyRuleRoleOnFirstSignIn(tx: Tx, userId: string): Promise<void> {
  const prior = await tx.execute(
    sql`SELECT 1 FROM audit_log WHERE actor_id = ${userId} AND action = 'auth.sign_in' LIMIT 1`,
  );
  if (prior.length > 0) return;
  const hit = await tx.execute(sql`
    WITH c (match_type, value) AS (
      SELECT 'github_login', lower(login) FROM users WHERE id = ${userId} AND login IS NOT NULL
      UNION ALL
      SELECT 'email', lower(email) FROM user_emails WHERE user_id = ${userId} AND verified
    )
    SELECT 1 FROM access_rules r JOIN c ON r.match_type = c.match_type AND r.value = c.value
    WHERE r.kind = 'allow' AND r.role = 'admin' LIMIT 1
  `);
  if (hit.length === 0) return;
  const changed = await tx.execute(
    sql`UPDATE users SET is_platform_admin = true, updated_at = now()
        WHERE id = ${userId} AND NOT is_platform_admin RETURNING id`,
  );
  if (changed.length === 0) return;
  await audit(tx, {
    actorId: userId,
    action: "user.platform_role_set",
    target: userId,
    metadata: { from: "member", to: "admin", via: "access_rule" },
  });
}

export type PlatformUser = {
  id: string;
  login: string | null;
  name: string;
  image: string | null;
  role: PlatformRole;
  createdAt: Date;
  lastSignInAt: Date | null;
};

export async function listPlatformUsers(db: DB): Promise<PlatformUser[]> {
  const rows = await db.execute<{
    id: string;
    login: string | null;
    name: string;
    image: string | null;
    is_platform_admin: boolean;
    created_at: Date;
    last_sign_in: Date | null;
  }>(sql`
    SELECT u.id, u.login, u.name, u.image, u.is_platform_admin, u.created_at,
           (SELECT max(a.ts) FROM audit_log a WHERE a.actor_id = u.id AND a.action = 'auth.sign_in') AS last_sign_in
    FROM users u
    ORDER BY u.is_platform_admin DESC, lower(coalesce(u.login, u.name))
  `);
  return rows.map((r) => ({
    id: r.id,
    login: r.login,
    name: r.name,
    image: r.image,
    role: fromFlag(r.is_platform_admin),
    createdAt: new Date(r.created_at),
    lastSignInAt: r.last_sign_in ? new Date(r.last_sign_in) : null,
  }));
}

export type SetRoleResult =
  | { ok: true; from: PlatformRole; to: PlatformRole }
  | { ok: false; error: "not_found" | "last_admin" };

// Change a user's platform role. All admin rows are locked first so two
// concurrent demotions can't both pass the "at least one admin" check.
export async function setPlatformRole(
  db: DB,
  actorId: string,
  targetId: string,
  role: PlatformRole,
): Promise<SetRoleResult> {
  return db.transaction(async (tx) => {
    const admins = await tx.execute<{ id: string }>(
      sql`SELECT id FROM users WHERE is_platform_admin FOR UPDATE`,
    );
    const target = await tx.execute<{ is_platform_admin: boolean }>(
      sql`SELECT is_platform_admin FROM users WHERE id = ${targetId} FOR UPDATE`,
    );
    const row = target[0];
    if (!row) return { ok: false, error: "not_found" } as const;
    const from = fromFlag(row.is_platform_admin);
    if (from === role) return { ok: true, from, to: role } as const;
    if (role === "member" && admins.length <= 1) return { ok: false, error: "last_admin" } as const;
    await tx.execute(
      sql`UPDATE users SET is_platform_admin = ${role === "admin"}, updated_at = now() WHERE id = ${targetId}`,
    );
    await audit(tx, {
      actorId,
      action: "user.platform_role_set",
      target: targetId,
      metadata: { from, to: role, via: "admin" },
    });
    return { ok: true, from, to: role } as const;
  });
}
