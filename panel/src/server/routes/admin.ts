import { desc, eq } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import { addAccessRule, removeAccessRule, ruleInput } from "../access";
import { audit } from "../audit";
import { accessRules, db, users } from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requirePlatformAdmin } from "../middleware";
import { listPlatformUsers, setPlatformRole, setRoleInput } from "../platform-roles";
import { listSessions } from "../sessions";
import { deleteSessionsFor } from "../signin";
import { auditPage, auditQuery } from "./audit";

export const admin = new Hono<Env>()
  .get("/admin/access-rules", requirePlatformAdmin(), async (c) => {
    const rules = await db()
      .select({
        id: accessRules.id,
        kind: accessRules.kind,
        matchType: accessRules.matchType,
        value: accessRules.value,
        note: accessRules.note,
        role: accessRules.role,
        createdAt: accessRules.createdAt,
        createdBy: users.login, // null for the MODULO_ADMINS bootstrap
      })
      .from(accessRules)
      .leftJoin(users, eq(users.id, accessRules.createdBy))
      .orderBy(desc(accessRules.createdAt));
    return c.json({ rules });
  })
  .post("/admin/access-rules", requirePlatformAdmin(), input("json", ruleInput), async (c) => {
    try {
      const out = await addAccessRule(db(), c.get("user").id, c.req.valid("json"));
      return c.json(out, 201);
    } catch (err) {
      if (isUniqueViolation(err)) return c.json({ error: "rule_exists" as const }, 409);
      throw err;
    }
  })
  .delete(
    "/admin/access-rules/:id",
    requirePlatformAdmin(),
    input("param", z.object({ id: z.uuid() })),
    async (c) => {
      const ok = await removeAccessRule(db(), c.get("user").id, c.req.valid("param").id);
      if (!ok) return c.json({ error: "not_found" as const }, 404);
      return c.json({ ok: true as const });
    },
  )
  // Platform users and their role (admin or member).
  .get("/admin/users", requirePlatformAdmin(), async (c) =>
    c.json({ users: await listPlatformUsers(db()) }),
  )
  .put(
    "/admin/users/:id/role",
    requirePlatformAdmin(),
    input("param", z.object({ id: z.uuid() })),
    input("json", setRoleInput),
    async (c) => {
      const out = await setPlatformRole(
        db(),
        c.get("user").id,
        c.req.valid("param").id,
        c.req.valid("json").role,
      );
      if (!out.ok) return c.json({ error: out.error }, out.error === "not_found" ? 404 : 409);
      return c.json({ ok: true as const, role: out.to });
    },
  )
  // Platform-wide audit log: every project and every sign-in event.
  .get("/admin/audit", requirePlatformAdmin(), input("query", auditQuery), async (c) =>
    c.json(await auditPage(undefined, c.req.valid("query"))),
  )
  // Sessions of one user. Platform admin only (account-level, like the rest of
  // /admin). An admin may sign out another admin: all admins are trusted and
  // this is the tool for a stolen cookie. The audit row names the actor.
  .get(
    "/admin/users/:id/sessions",
    requirePlatformAdmin(),
    input("param", z.object({ id: z.uuid() })),
    async (c) => {
      const { id } = c.req.valid("param");
      const [u] = await db().select({ id: users.id }).from(users).where(eq(users.id, id));
      if (!u) return c.json({ error: "not_found" as const }, 404);
      return c.json(await listSessions(id, c.get("sessionId")));
    },
  )
  .post(
    "/admin/users/:id/sessions/revoke",
    requirePlatformAdmin(),
    input("param", z.object({ id: z.uuid() })),
    async (c) => {
      const { id } = c.req.valid("param");
      const out = await db().transaction(async (tx) => {
        const [u] = await tx.select({ id: users.id }).from(users).where(eq(users.id, id));
        if (!u) return null;
        const count = await deleteSessionsFor(tx, id);
        await audit(tx, {
          actorId: c.get("user").id,
          action: "session.admin_revoke",
          target: id,
          metadata: { count },
        });
        return count;
      });
      if (out === null) return c.json({ error: "not_found" as const }, 404);
      return c.json({ ok: true as const, count: out });
    },
  );
