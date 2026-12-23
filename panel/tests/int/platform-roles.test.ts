import { addAccessRule } from "@server/access";
import { accessRules, auditLog, db, users } from "@server/db";
import { beforeSessionCreate } from "@server/signin";
import { and, eq, ne } from "drizzle-orm";
import { afterEach, describe, expect, it } from "vitest";
import { makeUser, request, tag } from "./helpers";

// Platform roles: admin and member.

const isAdmin = async (id: string) =>
  (await db().select().from(users).where(eq(users.id, id)))[0]?.isPlatformAdmin;
const roleAudits = (target: string) =>
  db()
    .select()
    .from(auditLog)
    .where(and(eq(auditLog.action, "user.platform_role_set"), eq(auditLog.target, target)));

describe("role from an access rule at first sign-in", () => {
  it("an admin rule makes a new user admin, and audits it", async () => {
    const t = tag();
    const u = await makeUser({ login: `adm-${t}`, allow: false, session: false });
    await db()
      .insert(accessRules)
      .values({ kind: "allow", matchType: "github_login", value: `adm-${t}`, role: "admin" });
    await beforeSessionCreate(u.id);
    expect(await isAdmin(u.id)).toBe(true);
    const rows = await roleAudits(u.id);
    expect(rows).toHaveLength(1);
    expect(rows[0]?.metadata).toEqual({ from: "member", to: "admin", via: "access_rule" });
  });

  it("highest role wins across matching rules (email admin beats login member)", async () => {
    const t = tag();
    const u = await makeUser({
      login: `hi-${t}`,
      allow: false,
      session: false,
      emails: [`hi-${t}@example.com`],
    });
    await db()
      .insert(accessRules)
      .values([
        { kind: "allow", matchType: "github_login", value: `hi-${t}` },
        { kind: "allow", matchType: "email", value: `hi-${t}@example.com`, role: "admin" },
      ]);
    await beforeSessionCreate(u.id);
    expect(await isAdmin(u.id)).toBe(true);
  });

  it("a member rule leaves a new user a member", async () => {
    const t = tag();
    const u = await makeUser({ login: `mem-${t}`, allow: false, session: false });
    await addAccessRule(db(), u.id, {
      kind: "allow",
      matchType: "github_login",
      value: `mem-${t}`,
    });
    await beforeSessionCreate(u.id);
    expect(await isAdmin(u.id)).toBe(false);
    expect(await roleAudits(u.id)).toHaveLength(0);
  });

  it("an admin rule added later does not change someone who has signed in before", async () => {
    const t = tag();
    const u = await makeUser({ login: `late-${t}`, session: false });
    await beforeSessionCreate(u.id); // first sign-in, member rule only
    await db()
      .update(accessRules)
      .set({ role: "admin" })
      .where(eq(accessRules.value, `late-${t}`));
    await beforeSessionCreate(u.id);
    expect(await isAdmin(u.id)).toBe(false);
  });
});

describe("the database CHECKs", () => {
  it("refuse admin on a domain rule and on a block rule", async () => {
    const t = tag();
    await expect(
      db()
        .insert(accessRules)
        .values({ kind: "allow", matchType: "email_domain", value: `${t}.dev`, role: "admin" }),
    ).rejects.toThrow();
    await expect(
      db()
        .insert(accessRules)
        .values({ kind: "block", matchType: "github_login", value: `b-${t}`, role: "admin" }),
    ).rejects.toThrow();
  });
});

describe("users API", () => {
  let demoted: string[] = [];
  afterEach(async () => {
    for (const id of demoted)
      await db().update(users).set({ isPlatformAdmin: true }).where(eq(users.id, id));
    demoted = [];
  });

  it("is admin-only", async () => {
    const m = await makeUser();
    const target = await makeUser();
    expect((await request(m, "GET", "/api/admin/users")).status).toBe(403);
    expect(
      (await request(m, "PUT", `/api/admin/users/${target.id}/role`, { role: "admin" })).status,
    ).toBe(403);
    expect((await request(null, "GET", "/api/admin/users")).status).toBe(401);
    expect(await isAdmin(target.id)).toBe(false);
  });

  it("lists users without emails and validates input", async () => {
    const a = await makeUser({ admin: true });
    const res = await request(a, "GET", "/api/admin/users");
    expect(res.status).toBe(200);
    const list = res.json.users as Array<Record<string, unknown>>;
    expect(list.find((u) => u.id === a.id)?.role).toBe("admin");
    expect(Object.keys(list[0] ?? {}).sort()).toEqual(
      ["createdAt", "id", "image", "lastSignInAt", "login", "name", "role"].sort(),
    );
    expect(
      (await request(a, "PUT", `/api/admin/users/${a.id}/role`, { role: "owner" })).status,
    ).toBe(400);
    expect(
      (await request(a, "PUT", `/api/admin/users/${crypto.randomUUID()}/role`, { role: "member" }))
        .status,
    ).toBe(404);
  });

  it("promotes and demotes with an audit row, and demotion bites on the next request", async () => {
    const a = await makeUser({ admin: true });
    const m = await makeUser();
    const up = await request(a, "PUT", `/api/admin/users/${m.id}/role`, { role: "admin" });
    expect(up.status).toBe(200);
    expect((await request(m, "GET", "/api/admin/users")).status).toBe(200);
    const down = await request(a, "PUT", `/api/admin/users/${m.id}/role`, { role: "member" });
    expect(down.status).toBe(200);
    expect((await request(m, "GET", "/api/admin/users")).status).toBe(403);

    const rows = await roleAudits(m.id);
    expect(rows.map((r) => r.metadata)).toEqual([
      { from: "member", to: "admin", via: "admin" },
      { from: "admin", to: "member", via: "admin" },
    ]);
    expect(rows.every((r) => r.actorId === a.id)).toBe(true);
  });

  it("refuses to demote the last admin, yourself included", async () => {
    const a = await makeUser({ admin: true });
    // Make `a` the only admin; restored afterwards (files run one at a time).
    const others = await db()
      .select({ id: users.id })
      .from(users)
      .where(and(eq(users.isPlatformAdmin, true), ne(users.id, a.id)));
    demoted = others.map((o) => o.id);
    await db()
      .update(users)
      .set({ isPlatformAdmin: false })
      .where(and(eq(users.isPlatformAdmin, true), ne(users.id, a.id)));

    const res = await request(a, "PUT", `/api/admin/users/${a.id}/role`, { role: "member" });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("last_admin");
    expect(await isAdmin(a.id)).toBe(true);

    // With a second admin, stepping down is fine.
    const b = await makeUser({ admin: true });
    const ok = await request(a, "PUT", `/api/admin/users/${a.id}/role`, { role: "member" });
    expect(ok.status).toBe(200);
    expect(await isAdmin(a.id)).toBe(false);
    expect(await isAdmin(b.id)).toBe(true);
  });
});
