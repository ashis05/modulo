import { auth } from "@server/auth";
import { auditLog, db, sessions } from "@server/db";
import { GROUPS, resetRateLimits } from "@server/ratelimit";
import { SESSION_MAX_AGE_MS } from "@server/sessions";
import { and, eq } from "drizzle-orm";
import { beforeEach, describe, expect, it } from "vitest";
import { addSessionRow, makeUser, request } from "./helpers";

beforeEach(() => resetRateLimits());

const DAY = 24 * 3600 * 1000;
const FIREFOX = "Mozilla/5.0 (X11; Linux x86_64; rv:130.0) Gecko/20100101 Firefox/130.0";
const SAFARI =
  "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1";

const rowsOf = (userId: string) =>
  db().select({ id: sessions.id }).from(sessions).where(eq(sessions.userId, userId));

const auditsOf = (action: string, target: string) =>
  db()
    .select()
    .from(auditLog)
    .where(and(eq(auditLog.action, action), eq(auditLog.target, target)));

describe("lifetime", () => {
  it("builds Better Auth with 7 days, a daily refresh and no cookie cache", async () => {
    const ctx = await auth().$context;
    expect(ctx.sessionConfig.expiresIn).toBe((7 * DAY) / 1000);
    expect(ctx.sessionConfig.updateAge).toBe(DAY / 1000);
    expect(auth().options.session?.cookieCache?.enabled).toBe(false);
  });
});

describe("GET /api/me/sessions", () => {
  it("lists the caller's sessions, marks the current one, and never shows a token", async () => {
    const u = await makeUser();
    const other = await addSessionRow(u.id, { ip: "203.0.113.9", userAgent: FIREFOX });
    const res = await request(u, "GET", "/api/me/sessions");
    expect(res.status).toBe(200);
    const list = res.json.sessions as Array<Record<string, unknown>>;
    expect(list).toHaveLength(2);
    expect(list.filter((s) => s.current)).toHaveLength(1);
    const row = list.find((s) => s.id === other.id);
    expect(row).toMatchObject({
      ip: "203.0.113.9",
      browser: "Firefox on Linux",
      current: false,
    });
    expect(Object.keys(row ?? {}).sort()).toEqual(
      ["browser", "createdAt", "current", "expiresAt", "id", "ip", "lastRefreshedAt"].sort(),
    );
    // No token key anywhere, and no token value either.
    const text = JSON.stringify(res.json);
    expect(text).not.toMatch(/token/i);
    expect(text).not.toContain(other.token);
    const [mine] = await db().select().from(sessions).where(eq(sessions.id, other.id));
    expect(text).not.toContain(mine?.token ?? "no-token");
  });

  it("describes browsers briefly and shows no other user's sessions", async () => {
    const a = await makeUser();
    const b = await makeUser();
    await addSessionRow(b.id, { userAgent: SAFARI });
    const res = await request(a, "GET", "/api/me/sessions");
    expect((res.json.sessions as unknown[]).length).toBe(1);
    const bs = await request(b, "GET", "/api/me/sessions");
    const browsers = (bs.json.sessions as Array<{ browser: string }>).map((s) => s.browser);
    expect(browsers).toContain("Safari on iOS");
    expect(browsers).toContain("Unknown browser");
  });

  it("is 401 without a session", async () => {
    expect((await request(null, "GET", "/api/me/sessions")).status).toBe(401);
  });
});

describe("DELETE /api/me/sessions/:id", () => {
  it("signs out one other session, audits it, and leaves the rest", async () => {
    const u = await makeUser();
    const other = await addSessionRow(u.id);
    const res = await request(u, "DELETE", `/api/me/sessions/${other.id}`);
    expect(res.status).toBe(200);
    expect(res.json.current).toBe(false);
    expect(await rowsOf(u.id)).toHaveLength(1);
    // The other cookie is dead, this one still works.
    expect((await request(other, "GET", "/api/me")).status).toBe(401);
    expect((await request(u, "GET", "/api/me")).status).toBe(200);
    const [a] = await auditsOf("session.revoke", u.id);
    expect(a?.actorId).toBe(u.id);
    expect(a?.metadata).toEqual({ count: 1 });
    expect(JSON.stringify(a)).not.toContain(other.id);
    expect(JSON.stringify(a)).not.toContain(other.token);
  });

  it("clears the cookie when it ends the session in use", async () => {
    const u = await makeUser();
    const [mine] = await rowsOf(u.id);
    const res = await request(u, "DELETE", `/api/me/sessions/${mine?.id}`);
    expect(res.status).toBe(200);
    expect(res.json.current).toBe(true);
    expect(res.headers.get("set-cookie") ?? "").toMatch(/better-auth\.session_token=;.*Max-Age=0/i);
    expect((await request(u, "GET", "/api/me")).status).toBe(401);
  });

  it("is a 404 for another user's session, which stays", async () => {
    const a = await makeUser();
    const b = await makeUser();
    const [theirs] = await rowsOf(a.id);
    const res = await request(b, "DELETE", `/api/me/sessions/${theirs?.id}`);
    expect(res.status).toBe(404);
    expect(await rowsOf(a.id)).toHaveLength(1);
    expect((await auditsOf("session.revoke", b.id)).length).toBe(0);
    // An id that does not exist looks the same.
    expect((await request(b, "DELETE", `/api/me/sessions/${crypto.randomUUID()}`)).status).toBe(
      404,
    );
    expect((await request(b, "DELETE", "/api/me/sessions/not-a-uuid")).status).toBe(400);
  });
});

describe("POST /api/me/sessions/revoke-all", () => {
  it("removes every session of the caller, none of another user's, and clears the cookie", async () => {
    const a = await makeUser();
    const b = await makeUser();
    await addSessionRow(a.id);
    await addSessionRow(a.id);
    const res = await request(a, "POST", "/api/me/sessions/revoke-all");
    expect(res.status).toBe(200);
    expect(res.json.count).toBe(3);
    expect(await rowsOf(a.id)).toHaveLength(0);
    expect(await rowsOf(b.id)).toHaveLength(1);
    expect(res.headers.get("set-cookie") ?? "").toMatch(/better-auth\.session_token=;.*Max-Age=0/i);
    // The old cookie is refused at once.
    expect((await request(a, "GET", "/api/me")).status).toBe(401);
    expect((await request(b, "GET", "/api/me")).status).toBe(200);
    const [row] = await auditsOf("session.revoke_all", a.id);
    expect(row?.actorId).toBe(a.id);
    expect(row?.metadata).toEqual({ count: 3 });
  });
});

describe("admin routes", () => {
  it("refuse a non-admin with 403 before reading anything", async () => {
    const user = await makeUser();
    const victim = await makeUser();
    // A real user and a random id both give 403: the check runs before any lookup.
    for (const id of [victim.id, crypto.randomUUID()]) {
      expect((await request(user, "GET", `/api/admin/users/${id}/sessions`)).status).toBe(403);
      expect((await request(user, "POST", `/api/admin/users/${id}/sessions/revoke`)).status).toBe(
        403,
      );
    }
    expect(await rowsOf(victim.id)).toHaveLength(1);
    expect((await request(null, "GET", `/api/admin/users/${victim.id}/sessions`)).status).toBe(401);
  });

  it("lists another user's sessions without tokens", async () => {
    const admin = await makeUser({ admin: true });
    const victim = await makeUser();
    const extra = await addSessionRow(victim.id, { ip: "198.51.100.4", userAgent: FIREFOX });
    const res = await request(admin, "GET", `/api/admin/users/${victim.id}/sessions`);
    expect(res.status).toBe(200);
    const list = res.json.sessions as Array<{ id: string; current: boolean; ip: string | null }>;
    expect(list).toHaveLength(2);
    expect(list.some((s) => s.current)).toBe(false);
    expect(list.find((s) => s.id === extra.id)?.ip).toBe("198.51.100.4");
    const text = JSON.stringify(res.json);
    expect(text).not.toMatch(/token/i);
    expect(text).not.toContain(extra.token);
    expect(
      (await request(admin, "GET", `/api/admin/users/${crypto.randomUUID()}/sessions`)).status,
    ).toBe(404);
  });

  it("signs a user out everywhere, audits the actor and count, and 404s an unknown user", async () => {
    const admin = await makeUser({ admin: true });
    const victim = await makeUser();
    await addSessionRow(victim.id);
    const res = await request(admin, "POST", `/api/admin/users/${victim.id}/sessions/revoke`);
    expect(res.status).toBe(200);
    expect(res.json.count).toBe(2);
    expect(await rowsOf(victim.id)).toHaveLength(0);
    expect((await request(victim, "GET", "/api/me")).status).toBe(401);
    // The admin's own session is untouched.
    expect((await request(admin, "GET", "/api/me")).status).toBe(200);
    const [row] = await auditsOf("session.admin_revoke", victim.id);
    expect(row?.actorId).toBe(admin.id);
    expect(row?.metadata).toEqual({ count: 2 });
    expect(
      (await request(admin, "POST", `/api/admin/users/${crypto.randomUUID()}/sessions/revoke`))
        .status,
    ).toBe(404);
  });

  it("lets an admin sign out another admin", async () => {
    const a = await makeUser({ admin: true });
    const b = await makeUser({ admin: true });
    const res = await request(a, "POST", `/api/admin/users/${b.id}/sessions/revoke`);
    expect(res.status).toBe(200);
    expect((await request(b, "GET", "/api/me")).status).toBe(401);
  });
});

describe("absolute cap", () => {
  it("ends a session older than 30 days even though it has not expired, and deletes the row", async () => {
    const u = await makeUser({ session: false });
    const old = await addSessionRow(u.id, { ageMs: SESSION_MAX_AGE_MS + DAY });
    expect((await request(old, "GET", "/api/me")).status).toBe(401);
    expect(await rowsOf(u.id)).toHaveLength(0);
  });

  it("keeps a session just inside the cap, and hides an over-cap row from the admin list", async () => {
    const admin = await makeUser({ admin: true });
    const u = await makeUser({ session: false });
    const fresh = await addSessionRow(u.id, { ageMs: SESSION_MAX_AGE_MS - DAY });
    const stale = await addSessionRow(u.id, { ageMs: SESSION_MAX_AGE_MS + DAY });
    const list = await request(admin, "GET", `/api/admin/users/${u.id}/sessions`);
    expect((list.json.sessions as Array<{ id: string }>).map((s) => s.id)).toEqual([fresh.id]);
    expect((await request(fresh, "GET", "/api/me")).status).toBe(200);
    expect((await request(stale, "GET", "/api/me")).status).toBe(401);
  });
});

describe("rate limit", () => {
  it("counts the new writes in the default write limit (429 after the max)", async () => {
    const u = await makeUser();
    for (let i = 0; i < GROUPS.write.max; i++) {
      const res = await request(u, "DELETE", `/api/me/sessions/${crypto.randomUUID()}`);
      expect(res.status).toBe(404);
    }
    const over = await request(u, "DELETE", `/api/me/sessions/${crypto.randomUUID()}`);
    expect(over.status).toBe(429);
  }, 60_000);
});
