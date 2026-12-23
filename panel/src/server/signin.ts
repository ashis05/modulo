import { AsyncLocalStorage } from "node:async_hooks";
import { APIError } from "better-auth/api";
import type { GithubProfile } from "better-auth/social-providers";
import { and, eq, isNull, sql } from "drizzle-orm";
import { audit } from "./audit";
import { config } from "./config";
import {
  accessRules,
  accounts,
  db,
  memberships,
  projectInvites,
  type Tx,
  userEmails,
  users,
} from "./db";
import { checkAccess, type Refusal } from "./gate";
import { applyRuleRoleOnFirstSignIn } from "./platform-roles";

// What GitHub told us during this sign-in. Captured in getGithubUserInfo and
// read by the session hook, within the same callback request.
export type GithubIdentity = {
  id: number;
  login: string;
  name: string | null;
  avatarUrl: string | null;
  verifiedEmails: string[];
};

type SignInContext = { github?: GithubIdentity };
const signInContext = new AsyncLocalStorage<SignInContext>();

// Wrap every /api/auth request so the two halves of sign-in can share data.
export function withSignInContext<T>(fn: () => Promise<T>): Promise<T> {
  return signInContext.run({}, fn);
}

type GithubEmail = { email: string; primary: boolean; verified: boolean };

async function github<T>(path: string, token: string): Promise<T> {
  const res = await fetch(`https://api.github.com${path}`, {
    headers: {
      Authorization: `Bearer ${token}`,
      Accept: "application/vnd.github+json",
      "X-GitHub-Api-Version": "2022-11-28",
      "User-Agent": "modulo-panel",
    },
    redirect: "error",
  });
  // Status only: the body may echo request details.
  if (!res.ok) throw new Error(`GitHub ${path} returned ${res.status}`);
  return (await res.json()) as T;
}

// Replaces Better Auth's built-in GitHub user lookup: same two calls, but we
// keep every verified email for the gate instead of only the primary one.
export async function getGithubUserInfo(tokens: { accessToken?: string | undefined }) {
  const token = tokens.accessToken;
  if (!token) return null;
  const [profile, emails] = await Promise.all([
    github<GithubProfile>("/user", token),
    github<GithubEmail[]>("/user/emails", token),
  ]);
  const verified = emails.filter((e) => e.verified);
  const primary = emails.find((e) => e.primary) ?? verified[0] ?? emails[0];
  const email = profile.email ?? primary?.email ?? null;

  const store = signInContext.getStore();
  if (store) {
    store.github = {
      id: Number(profile.id), // typed as string by Better Auth; GitHub sends a number
      login: profile.login,
      name: profile.name,
      avatarUrl: profile.avatar_url,
      verifiedEmails: verified.map((e) => e.email),
    };
  }

  return {
    // No id here: Better Auth takes the account id from the raw profile.
    user: {
      name: profile.name || profile.login,
      email,
      image: profile.avatar_url ?? undefined,
      emailVerified: emails.some((e) => e.email === email && e.verified),
    },
    data: profile,
  };
}

// Store GitHub's view of the user: identity columns and verified emails.
async function syncIdentity(tx: Tx, userId: string, g: GithubIdentity) {
  await tx
    .update(users)
    .set({
      githubId: g.id,
      login: g.login,
      name: g.name || g.login,
      image: g.avatarUrl,
      updatedAt: new Date(),
    })
    .where(eq(users.id, userId));
  await tx.delete(userEmails).where(eq(userEmails.userId, userId));
  const unique = [...new Map(g.verifiedEmails.map((e) => [e.toLowerCase(), e])).values()];
  if (unique.length > 0) {
    await tx.insert(userEmails).values(unique.map((email) => ({ userId, email, verified: true })));
  }
}

// MODULO_ADMINS: platform admin flag plus an allow rule for the login, so a
// fresh database has someone who can get in. It only ever grants.
async function bootstrapAdmin(tx: Tx, userId: string, login: string) {
  if (!config().admins.has(login.toLowerCase())) return;
  await tx.update(users).set({ isPlatformAdmin: true }).where(eq(users.id, userId));
  await tx
    .insert(accessRules)
    .values({
      kind: "allow",
      matchType: "github_login",
      value: login.toLowerCase(),
      note: "MODULO_ADMINS bootstrap",
      createdBy: null,
    })
    .onConflictDoNothing();
}

// Pending invites for this login become memberships. Only called after the
// gate has said yes. An existing membership keeps its role.
async function acceptInvites(tx: Tx, userId: string, login: string) {
  const accepted = await tx
    .update(projectInvites)
    .set({ acceptedAt: new Date() })
    .where(
      and(
        eq(projectInvites.githubLogin, login.toLowerCase()),
        isNull(projectInvites.acceptedAt),
        isNull(projectInvites.revokedAt),
      ),
    )
    .returning({
      id: projectInvites.id,
      projectId: projectInvites.projectId,
      role: projectInvites.role,
    });
  for (const inv of accepted) {
    const added = await tx
      .insert(memberships)
      .values({ projectId: inv.projectId, userId, role: inv.role })
      .onConflictDoNothing()
      .returning({ id: memberships.id });
    await audit(tx, {
      actorId: userId,
      projectId: inv.projectId,
      action: "invite.accepted",
      target: inv.id,
      metadata: { role: inv.role, membershipCreated: added.length > 0 },
    });
  }
}

export class SignInRefused extends APIError {
  constructor(reason: Refusal) {
    // The callback turns `code` into ?error=<code> on the refused page.
    super("FORBIDDEN", { code: reason, message: "Access refused" });
  }
}

// Runs before Better Auth creates a session, for every sign-in. Throwing
// stops the session from ever existing.
export async function beforeSessionCreate(userId: string): Promise<void> {
  const g = signInContext.getStore()?.github;
  const outcome = await db().transaction(async (tx) => {
    if (g) {
      await syncIdentity(tx, userId, g);
      await bootstrapAdmin(tx, userId, g.login);
    }
    const access = await checkAccess(tx, userId);
    const [row] = await tx.select({ login: users.login }).from(users).where(eq(users.id, userId));
    const login = row?.login ?? null;
    if (access !== "allowed") {
      // Keep the user row for the audit trail, but not their GitHub tokens.
      await tx
        .update(accounts)
        .set({ accessToken: null, refreshToken: null, idToken: null })
        .where(eq(accounts.userId, userId));
      await audit(tx, {
        actorId: userId,
        action: "auth.refused",
        target: login,
        metadata: { reason: access },
      });
      return access;
    }
    await applyRuleRoleOnFirstSignIn(tx, userId);
    if (login) await acceptInvites(tx, userId, login);
    await audit(tx, { actorId: userId, action: "auth.sign_in", target: login });
    return access;
  });
  if (outcome !== "allowed") throw new SignInRefused(outcome);
}

// Used by the gate middleware and block rules: end every session.
// Returns how many rows it removed (a revoke's audit row records the count).
export async function deleteSessionsFor(tx: Tx, userId: string): Promise<number> {
  const rows = await tx.execute(sql`DELETE FROM sessions WHERE user_id = ${userId} RETURNING id`);
  return rows.length;
}
