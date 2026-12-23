import { and, eq } from "drizzle-orm";
import { Hono } from "hono";
import { setCookie } from "hono/cookie";
import { z } from "zod";
import { audit } from "../audit";
import { auth } from "../auth";
import { db, sessions, userEmails, users } from "../db";
import { input } from "../http";
import { type Env, requireUser } from "../middleware";
import { listSessions } from "../sessions";
import { deleteSessionsFor } from "../signin";

// Profile fields, and the caller's own sessions as rows without tokens. Nothing
// here returns a token, an account row or a cookie value. These routes are
// account-level (the caller's own data), so they use requireUser(), not can().
const patchMe = z.object({ name: z.string().trim().min(1).max(80) });

async function profile(id: string) {
  const database = db();
  const [u] = await database
    .select({
      id: users.id,
      name: users.name,
      login: users.login,
      image: users.image,
      isPlatformAdmin: users.isPlatformAdmin,
      createdAt: users.createdAt,
    })
    .from(users)
    .where(eq(users.id, id));
  if (!u) return null;
  // Verified emails as GitHub reported them at the last sign-in.
  const emails = await database
    .select({ email: userEmails.email, verified: userEmails.verified })
    .from(userEmails)
    .where(eq(userEmails.userId, id))
    .orderBy(userEmails.email);
  return { ...u, emails };
}

// Expire the session cookie the way Better Auth sets it (same name and
// attributes, which carry __Secure- and secure in production).
async function clearSessionCookie(c: Parameters<typeof setCookie>[0]) {
  const { name, attributes } = (await auth().$context).authCookies.sessionToken;
  setCookie(c, name, "", {
    path: attributes.path ?? "/",
    secure: attributes.secure,
    httpOnly: attributes.httpOnly,
    sameSite: "Lax",
    maxAge: 0,
  });
}

export const me = new Hono<Env>()
  .get("/me", requireUser(), async (c) => {
    const p = await profile(c.get("user").id);
    if (!p) return c.json({ error: "not_found" as const }, 404);
    return c.json(p);
  })
  .patch("/me", requireUser(), input("json", patchMe), async (c) => {
    const { name } = c.req.valid("json");
    const id = c.get("user").id;
    await db().update(users).set({ name, updatedAt: new Date() }).where(eq(users.id, id));
    const p = await profile(id);
    if (!p) return c.json({ error: "not_found" as const }, 404);
    return c.json(p);
  })
  // ---- own sessions ---------------------------------------------------------
  .get("/me/sessions", requireUser(), async (c) =>
    c.json(await listSessions(c.get("user").id, c.get("sessionId"))),
  )
  // Sign out everywhere, this browser included.
  .post("/me/sessions/revoke-all", requireUser(), async (c) => {
    const userId = c.get("user").id;
    const count = await db().transaction(async (tx) => {
      const n = await deleteSessionsFor(tx, userId);
      await audit(tx, {
        actorId: userId,
        action: "session.revoke_all",
        target: userId,
        metadata: { count: n },
      });
      return n;
    });
    await clearSessionCookie(c);
    return c.json({ ok: true as const, count });
  })
  // Own rows only: another user's id is a 404, so ids cannot be probed.
  .delete(
    "/me/sessions/:id",
    requireUser(),
    input("param", z.object({ id: z.uuid() })),
    async (c) => {
      const userId = c.get("user").id;
      const { id } = c.req.valid("param");
      const found = await db().transaction(async (tx) => {
        const rows = await tx
          .delete(sessions)
          .where(and(eq(sessions.id, id), eq(sessions.userId, userId)))
          .returning({ id: sessions.id });
        if (rows.length === 0) return false;
        await audit(tx, {
          actorId: userId,
          action: "session.revoke",
          target: userId,
          metadata: { count: 1 },
        });
        return true;
      });
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const current = id === c.get("sessionId");
      if (current) await clearSessionCookie(c);
      return c.json({ ok: true as const, current });
    },
  );
