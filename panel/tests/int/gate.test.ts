import { addAccessRule } from "@server/access";
import { accounts, auditLog, db, projectInvites, sessions, userEmails } from "@server/db";
import { checkAccess } from "@server/gate";
import { beforeSessionCreate, SignInRefused } from "@server/signin";
import { and, eq } from "drizzle-orm";
import { describe, expect, it } from "vitest";
import { addRule, addSession, makeProject, makeUser, request, tag } from "./helpers";

const sessionCount = async (userId: string) =>
  (await db().select().from(sessions).where(eq(sessions.userId, userId))).length;

describe("checkAccess against the database", () => {
  it("matches login, email and domain, ignoring letter case", async () => {
    const t = tag();
    const byLogin = await makeUser({ login: `MiXed-${t}`, allow: false });
    await addRule("allow", "github_login", `mixed-${t}`);
    expect(await checkAccess(db(), byLogin.id)).toBe("allowed");

    const byEmail = await makeUser({ allow: false, emails: [`Me.${t}@Example.COM`] });
    expect(await checkAccess(db(), byEmail.id)).toBe("not_allowlisted");
    await addRule("allow", "email", `me.${t}@example.com`);
    expect(await checkAccess(db(), byEmail.id)).toBe("allowed");

    const byDomain = await makeUser({ allow: false, emails: [`a@${t}.dev`] });
    await addRule("allow", "email_domain", `${t}.dev`);
    expect(await checkAccess(db(), byDomain.id)).toBe("allowed");
  });

  it("lets a block beat an allow", async () => {
    const t = tag();
    const u = await makeUser({ emails: [`x@${t}.org`] });
    expect(await checkAccess(db(), u.id)).toBe("allowed");
    await addRule("block", "email_domain", `${t}.org`);
    expect(await checkAccess(db(), u.id)).toBe("blocked");
  });

  it("ignores unverified emails", async () => {
    const t = tag();
    const u = await makeUser({ allow: false });
    await db()
      .insert(userEmails)
      .values({ userId: u.id, email: `z@${t}.io`, verified: false });
    await addRule("allow", "email_domain", `${t}.io`);
    expect(await checkAccess(db(), u.id)).toBe("not_allowlisted");
  });
});

describe("sign-in gate (beforeSessionCreate)", () => {
  it("refuses a user who isn't allowlisted, audits it and drops their tokens", async () => {
    const u = await makeUser({ allow: false, session: false, account: true });
    await expect(beforeSessionCreate(u.id)).rejects.toBeInstanceOf(SignInRefused);

    const rows = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, u.id), eq(auditLog.action, "auth.refused")));
    expect(rows).toHaveLength(1);
    expect(rows[0]?.metadata).toEqual({ reason: "not_allowlisted" });
    expect(rows[0]?.target).toBe(u.login);

    const [acct] = await db().select().from(accounts).where(eq(accounts.userId, u.id));
    expect(acct?.accessToken).toBeNull();
    expect(acct?.refreshToken).toBeNull();
    expect(acct?.idToken).toBeNull();
    expect(await sessionCount(u.id)).toBe(0);
  });

  it("lets an allowlisted user in and writes auth.sign_in", async () => {
    const u = await makeUser({ session: false, account: true });
    await beforeSessionCreate(u.id);
    const rows = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, u.id), eq(auditLog.action, "auth.sign_in")));
    expect(rows).toHaveLength(1);
    const [acct] = await db().select().from(accounts).where(eq(accounts.userId, u.id));
    expect(acct?.accessToken).toBe("fake-access");
  });

  it("refuses a blocked user and leaves their invite pending", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "owner"]]);
    const login = `invitee-${tag()}`;
    await addRule("allow", "github_login", login);
    const invited = await request(owner, "POST", `/api/projects/${project.slug}/invites`, {
      login,
      role: "developer",
    });
    expect(invited.status).toBe(201);
    expect(invited.json.status).toBe("pending");

    // The invitee exists, then gets blocked before signing in.
    const u = await makeUser({ login, session: false, account: true });
    await addRule("block", "github_login", login);
    const err = await beforeSessionCreate(u.id).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(SignInRefused);

    const [inv] = await db()
      .select()
      .from(projectInvites)
      .where(and(eq(projectInvites.projectId, project.id), eq(projectInvites.githubLogin, login)));
    expect(inv?.acceptedAt).toBeNull();
    expect(inv?.revokedAt).toBeNull();
    const refused = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, u.id), eq(auditLog.action, "auth.refused")));
    expect(refused[0]?.metadata).toEqual({ reason: "blocked" });
  });

  it("accepts a pending invite when an allowed user signs in", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "owner"]]);
    const login = `joiner-${tag()}`;
    await addRule("allow", "github_login", login);
    await request(owner, "POST", `/api/projects/${project.slug}/invites`, {
      login,
      role: "viewer",
    });
    const u = await makeUser({ login, allow: false, session: false });
    await beforeSessionCreate(u.id);
    const res = await request(
      { cookie: await addSession(u.id) },
      "GET",
      `/api/projects/${project.slug}`,
    );
    expect(res.status).toBe(200);
    expect(res.json.role).toBe("viewer");
  });
});

describe("blocking an open session", () => {
  it("POST /api/admin/access-rules (block) ends the matching user's sessions", async () => {
    const t = tag();
    const admin = await makeUser({ admin: true });
    const victim = await makeUser({ emails: [`v@${t}.example`] });
    const bystander = await makeUser({ emails: [`b@other-${t}.example`] });

    expect((await request(victim, "GET", "/api/me")).status).toBe(200);

    const res = await request(admin, "POST", "/api/admin/access-rules", {
      kind: "block",
      matchType: "email_domain",
      value: `${t}.example`,
    });
    expect(res.status).toBe(201);
    expect(res.json.signedOut).toBe(1);

    // The session row is gone, so the cookie no longer authenticates.
    expect(await sessionCount(victim.id)).toBe(0);
    expect((await request(victim, "GET", "/api/me")).status).toBe(401);
    // Others are untouched.
    expect((await request(bystander, "GET", "/api/me")).status).toBe(200);
    expect((await request(admin, "GET", "/api/me")).status).toBe(200);

    const logged = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, admin.id), eq(auditLog.action, "access.rule_added")));
    expect(logged.some((r) => (r.metadata as { signedOut?: number }).signedOut === 1)).toBe(true);
  });

  it("answers 401 refused and deletes sessions when a rule changed behind the app's back", async () => {
    const u = await makeUser();
    const extra = await addSession(u.id);
    expect((await request(u, "GET", "/api/me")).status).toBe(200);

    // A block that arrives without going through addAccessRule.
    await addRule("block", "github_login", u.login.toLowerCase());
    const res = await request(u, "GET", "/api/me");
    expect(res.status).toBe(401);
    expect(res.json).toEqual({ error: "refused", reason: "blocked" });
    expect(await sessionCount(u.id)).toBe(0);
    expect((await request({ cookie: extra }, "GET", "/api/me")).status).toBe(401);
  });

  it("also refuses a user whose allow rule was removed", async () => {
    const u = await makeUser({ allow: false });
    const res = await request(u, "GET", "/api/me");
    expect(res.status).toBe(401);
    expect(res.json).toEqual({ error: "refused", reason: "not_allowlisted" });
  });

  it("addAccessRule(block) with no matching user signs nobody out", async () => {
    const admin = await makeUser({ admin: true });
    const out = await addAccessRule(db(), admin.id, {
      kind: "block",
      matchType: "github_login",
      value: `nobody-${tag()}`,
    });
    expect(out.signedOut).toBe(0);
  });
});

describe("session cookies", () => {
  it("rejects a cookie with a bad signature", async () => {
    const u = await makeUser();
    const forged = u.cookie.replace(/.$/, (c) => (c === "A" ? "B" : "A"));
    expect((await request({ cookie: forged }, "GET", "/api/me")).status).toBe(401);
  });
});
