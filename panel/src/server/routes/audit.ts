import { and, desc, eq, lt, type SQL } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import { auditLog, db, users } from "../db";
import { input, PAGE } from "../http";
import { type Env, requireCan } from "../middleware";

export const auditQuery = z.object({
  cursor: z.coerce.number().int().positive().optional(),
  limit: z.coerce.number().int().min(1).max(PAGE.max).default(PAGE.default),
});

// One page, newest first. `cursor` is the id of the last row seen; the
// next page holds ids below it.
export async function auditPage(where: SQL | undefined, q: z.infer<typeof auditQuery>) {
  const rows = await db()
    .select({
      id: auditLog.id,
      ts: auditLog.ts,
      action: auditLog.action,
      target: auditLog.target,
      metadata: auditLog.metadata,
      projectId: auditLog.projectId,
      actor: { id: users.id, login: users.login, name: users.name },
    })
    .from(auditLog)
    .leftJoin(users, eq(users.id, auditLog.actorId))
    .where(and(where, q.cursor ? lt(auditLog.id, q.cursor) : undefined))
    .orderBy(desc(auditLog.id))
    .limit(q.limit + 1);
  const items = rows.slice(0, q.limit);
  const last = items[items.length - 1];
  return { items, nextCursor: rows.length > q.limit && last ? String(last.id) : null };
}

export const projectAudit = new Hono<Env>().get(
  "/projects/:slug/audit",
  requireCan("member.manage"),
  input("query", auditQuery),
  async (c) =>
    c.json(await auditPage(eq(auditLog.projectId, c.get("project").id), c.req.valid("query"))),
);
