import { sql } from "drizzle-orm";
import { z } from "zod";
import { audit } from "./audit";
import { accessRules, type DB } from "./db";
import type { MatchType } from "./gate";
import { deleteSessionsFor } from "./signin";

// Input for adding a rule. Mirrors the CHECKs on access_rules.value; the
// database stays the final judge.
export const ruleInput = z
  .object({
    kind: z.enum(["allow", "block"]),
    matchType: z.enum(["github_login", "email", "email_domain"]),
    value: z.string().trim().toLowerCase().min(1).max(254),
    note: z.string().trim().max(200).optional(),
    // Platform role the rule gives at first sign-in.
    role: z.enum(["admin", "member"]).default("member"),
  })
  .superRefine((r, ctx) => {
    // Mirrors access_rules_admin_role_check.
    if (r.role === "admin" && (r.kind !== "allow" || r.matchType === "email_domain"))
      ctx.addIssue({
        code: "custom",
        path: ["role"],
        message: "Admin only on an allow rule for a GitHub username or an email",
      });
    const ok =
      r.matchType === "github_login"
        ? !/[@\s]/.test(r.value)
        : r.matchType === "email"
          ? /^[^@\s]+@[^@\s]+$/.test(r.value)
          : /^[^@\s]+\.[^@\s]+$/.test(r.value);
    if (!ok)
      ctx.addIssue({ code: "custom", path: ["value"], message: `Not a valid ${r.matchType}` });
  });
export type RuleInput = z.input<typeof ruleInput>;

// Ids of every user a rule matches: same matching as checkAccess, run the
// other way round.
async function matchingUserIds(
  tx: Parameters<Parameters<DB["transaction"]>[0]>[0],
  t: MatchType,
  value: string,
) {
  const rows = await tx.execute<{ id: string }>(
    t === "github_login"
      ? sql`SELECT id FROM users WHERE lower(login) = ${value}`
      : t === "email"
        ? sql`SELECT DISTINCT user_id AS id FROM user_emails WHERE verified AND lower(email) = ${value}`
        : sql`SELECT DISTINCT user_id AS id FROM user_emails WHERE verified AND lower(split_part(email, '@', 2)) = ${value}`,
  );
  return rows.map((r) => r.id);
}

// Insert a rule. A block rule also ends the sessions of everyone it matches,
// in the same transaction. Returns the rule id and how many users were signed out.
export async function addAccessRule(db: DB, actorId: string, input: RuleInput) {
  const r = ruleInput.parse(input);
  return db.transaction(async (tx) => {
    const [row] = await tx
      .insert(accessRules)
      .values({ ...r, note: r.note ?? null, createdBy: actorId })
      .returning({ id: accessRules.id });
    if (!row) throw new Error("access rule insert returned no row");
    let signedOut = 0;
    if (r.kind === "block") {
      const ids = await matchingUserIds(tx, r.matchType, r.value);
      for (const id of ids) await deleteSessionsFor(tx, id);
      signedOut = ids.length;
    }
    await audit(tx, {
      actorId,
      action: "access.rule_added",
      target: row.id,
      metadata: { kind: r.kind, matchType: r.matchType, value: r.value, role: r.role, signedOut },
    });
    return { id: row.id, signedOut };
  });
}

export async function removeAccessRule(db: DB, actorId: string, ruleId: string): Promise<boolean> {
  return db.transaction(async (tx) => {
    const rows = await tx.execute<{
      kind: string;
      match_type: string;
      value: string;
      role: string;
    }>(sql`DELETE FROM access_rules WHERE id = ${ruleId} RETURNING kind, match_type, value, role`);
    const gone = rows[0];
    if (!gone) return false;
    await audit(tx, {
      actorId,
      action: "access.rule_removed",
      target: ruleId,
      metadata: { kind: gone.kind, matchType: gone.match_type, value: gone.value, role: gone.role },
    });
    return true;
  });
}
