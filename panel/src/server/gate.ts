import { sql } from "drizzle-orm";
import type { DB, Tx } from "./db";

// The sign-in gate: who may use modulo at all. Runs at sign-in and on every
// API request, against what's stored: the user's GitHub login and
// their verified emails. It never calls GitHub.

export type Access = "allowed" | "blocked" | "not_allowlisted";
export type Refusal = Exclude<Access, "allowed">;

export type MatchType = "github_login" | "email" | "email_domain";
export type Candidate = { matchType: MatchType; value: string };
export type Rule = { kind: "allow" | "block"; matchType: MatchType; value: string };

// Everything a user can be matched on, lowercased.
export function candidates(login: string | null, verifiedEmails: readonly string[]): Candidate[] {
  const out: Candidate[] = [];
  if (login) out.push({ matchType: "github_login", value: login.toLowerCase() });
  for (const raw of verifiedEmails) {
    const email = raw.toLowerCase();
    out.push({ matchType: "email", value: email });
    const at = email.lastIndexOf("@");
    if (at > 0 && at < email.length - 1) {
      out.push({ matchType: "email_domain", value: email.slice(at + 1) });
    }
  }
  return out;
}

// Any matching block wins. Otherwise any matching allow lets you in.
export function decide(cands: readonly Candidate[], rules: readonly Rule[]): Access {
  const hits = rules.filter((r) =>
    cands.some((c) => c.matchType === r.matchType && c.value === r.value.toLowerCase()),
  );
  if (hits.some((r) => r.kind === "block")) return "blocked";
  if (hits.some((r) => r.kind === "allow")) return "allowed";
  return "not_allowlisted";
}

// One query: the kinds of every rule that matches this user.
export async function checkAccess(q: DB | Tx, userId: string): Promise<Access> {
  const rows = await q.execute<{ kind: "allow" | "block" }>(sql`
    WITH c (match_type, value) AS (
      SELECT 'github_login', lower(login) FROM users WHERE id = ${userId} AND login IS NOT NULL
      UNION ALL
      SELECT 'email', lower(email) FROM user_emails WHERE user_id = ${userId} AND verified
      UNION ALL
      SELECT 'email_domain', lower(split_part(email, '@', 2)) FROM user_emails WHERE user_id = ${userId} AND verified
    )
    SELECT DISTINCT r.kind FROM access_rules r JOIN c ON r.match_type = c.match_type AND r.value = c.value
  `);
  const kinds = new Set(rows.map((r) => r.kind));
  if (kinds.has("block")) return "blocked";
  if (kinds.has("allow")) return "allowed";
  return "not_allowlisted";
}
