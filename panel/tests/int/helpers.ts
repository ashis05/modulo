// Test-only fixtures: users, sessions, rules and requests, inserted straight
// into the database. This lives under tests/ so it can never be bundled into
// the server (main.ts imports nothing from here), and it refuses to load
// unless NODE_ENV=test.

import { createHmac, randomBytes } from "node:crypto";
import { api } from "@server/app";
import {
  accessRules,
  accounts,
  db,
  memberships,
  projects,
  sessions,
  userEmails,
  users,
} from "@server/db";
import type { Role } from "@server/permissions";

if (process.env.NODE_ENV !== "test") throw new Error("tests/int/helpers.ts is for NODE_ENV=test");

export const tag = () => randomBytes(4).toString("hex");

export type TestUser = { id: string; login: string; cookie: string };

// Better Auth reads the session from the cookie `better-auth.session_token`
// (no __Secure- prefix outside production). Its value is
// encodeURIComponent(`${token}.${base64(HMAC-SHA256(secret, token))}`), the
// signing in better-call's crypto.ts. We sign with the same test secret
// setup.ts gives the app.
function signedCookie(token: string): string {
  const secret = process.env.BETTER_AUTH_SECRET ?? "";
  const sig = createHmac("sha256", secret).update(token).digest("base64");
  return `better-auth.session_token=${encodeURIComponent(`${token}.${sig}`)}`;
}

export async function addSession(userId: string): Promise<string> {
  return (await addSessionRow(userId)).cookie;
}

// A session with a chosen age, address and browser; returns its row id and the cookie.
export async function addSessionRow(
  userId: string,
  opts: { ageMs?: number; ip?: string; userAgent?: string } = {},
): Promise<{ id: string; token: string; cookie: string }> {
  const token = randomBytes(24).toString("hex");
  const createdAt = new Date(Date.now() - (opts.ageMs ?? 0));
  const [row] = await db()
    .insert(sessions)
    .values({
      userId,
      token,
      expiresAt: new Date(Date.now() + 3600_000),
      createdAt,
      updatedAt: createdAt,
      ipAddress: opts.ip ?? null,
      userAgent: opts.userAgent ?? null,
    })
    .returning({ id: sessions.id });
  if (!row) throw new Error("session insert failed");
  return { id: row.id, token, cookie: signedCookie(token) };
}

type UserOpts = {
  login?: string;
  emails?: string[]; // verified emails
  admin?: boolean;
  allow?: boolean; // add an allow rule for the login (default true)
  session?: boolean; // open a session (default true)
  account?: boolean; // add an account row holding fake GitHub tokens
};

export async function makeUser(opts: UserOpts = {}): Promise<TestUser> {
  const login = opts.login ?? `user-${tag()}`;
  const [u] = await db()
    .insert(users)
    .values({
      name: login,
      email: `${login.toLowerCase()}@users.test`,
      login,
      isPlatformAdmin: opts.admin ?? false,
    })
    .returning({ id: users.id });
  if (!u) throw new Error("user insert failed");
  if (opts.emails?.length) {
    await db()
      .insert(userEmails)
      .values(opts.emails.map((email) => ({ userId: u.id, email, verified: true })));
  }
  if (opts.account) {
    await db().insert(accounts).values({
      userId: u.id,
      providerId: "github",
      accountId: tag(),
      accessToken: "fake-access",
      refreshToken: "fake-refresh",
      idToken: "fake-id",
    });
  }
  if (opts.allow ?? true) await addRule("allow", "github_login", login.toLowerCase());
  const cookie = opts.session === false ? "" : await addSession(u.id);
  return { id: u.id, login, cookie };
}

export async function addRule(
  kind: "allow" | "block",
  matchType: "github_login" | "email" | "email_domain",
  value: string,
) {
  await db().insert(accessRules).values({ kind, matchType, value }).onConflictDoNothing();
}

export async function makeProject(members: Array<[TestUser, Role]>) {
  const slug = `p-${tag()}`;
  const [p] = await db()
    .insert(projects)
    .values({ slug, name: slug })
    .returning({ id: projects.id });
  if (!p) throw new Error("project insert failed");
  for (const [user, role] of members) {
    await db().insert(memberships).values({ projectId: p.id, userId: user.id, role });
  }
  return { id: p.id, slug };
}

export async function request(
  user: Pick<TestUser, "cookie"> | null,
  method: string,
  path: string,
  body?: unknown,
) {
  // Same origin as the panel itself, as a browser sends it (see src/server/csrf.ts).
  const headers: Record<string, string> = { origin: process.env.BETTER_AUTH_URL ?? "" };
  if (user?.cookie) headers.cookie = user.cookie;
  if (body !== undefined) headers["content-type"] = "application/json";
  const res = await api.request(path, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  let json: Record<string, unknown> = {};
  try {
    json = text ? JSON.parse(text) : {};
  } catch {
    // not JSON
  }
  return { status: res.status, json, headers: res.headers };
}
