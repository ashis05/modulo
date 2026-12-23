import { and, eq } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import { audit } from "../audit";
import { db, memberships, type Tx, users } from "../db";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { isRole, type Role } from "../permissions";
import { ApiError, checkMemberChange, roleSchema } from "../rules";

const memberParams = z.object({ userId: z.uuid() });

// Number of owners, read under a row lock so two concurrent demotions can't
// both see "two owners" and leave none.
export async function lockedOwnerCount(tx: Tx, projectId: string): Promise<number> {
  const owners = await tx
    .select({ id: memberships.id })
    .from(memberships)
    .where(and(eq(memberships.projectId, projectId), eq(memberships.role, "owner")))
    .for("update");
  return owners.length;
}

export const members = new Hono<Env>()
  .get("/projects/:slug/members", requireCan("project.view"), async (c) => {
    const rows = await db()
      .select({
        userId: users.id,
        login: users.login,
        name: users.name,
        image: users.image,
        role: memberships.role,
        joinedAt: memberships.createdAt,
      })
      .from(memberships)
      .innerJoin(users, eq(users.id, memberships.userId))
      .where(eq(memberships.projectId, c.get("project").id))
      .orderBy(memberships.createdAt);
    return c.json({ members: rows });
  })
  .patch(
    "/projects/:slug/members/:userId",
    requireCan("member.manage"),
    input("param", memberParams),
    input("json", z.object({ role: roleSchema })),
    async (c) => {
      const project = c.get("project");
      const actor = c.get("user");
      const { userId } = c.req.valid("param");
      const { role: newRole } = c.req.valid("json");
      const result = await db().transaction(async (tx) => {
        const ownerCount = await lockedOwnerCount(tx, project.id);
        const [target] = await tx
          .select({ role: memberships.role })
          .from(memberships)
          .where(and(eq(memberships.projectId, project.id), eq(memberships.userId, userId)));
        if (!target || !isRole(target.role)) throw new ApiError(404, "member_not_found");
        const targetRole: Role = target.role;
        if (targetRole === newRole) return { userId, role: newRole };
        const code = checkMemberChange({
          actorId: actor.id,
          actorIsPlatformAdmin: actor.isPlatformAdmin,
          actorRole: c.get("role"),
          targetUserId: userId,
          targetRole,
          newRole,
          ownerCount,
        });
        if (code) throw new ApiError(403, code);
        await tx
          .update(memberships)
          .set({ role: newRole, updatedAt: new Date() })
          .where(and(eq(memberships.projectId, project.id), eq(memberships.userId, userId)));
        await audit(tx, {
          actorId: actor.id,
          projectId: project.id,
          action: "member.role_changed",
          target: userId,
          metadata: { from: targetRole, to: newRole },
        });
        return { userId, role: newRole };
      });
      return c.json(result);
    },
  )
  .delete(
    "/projects/:slug/members/:userId",
    requireCan("member.manage"),
    input("param", memberParams),
    async (c) => {
      const project = c.get("project");
      const actor = c.get("user");
      const { userId } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const ownerCount = await lockedOwnerCount(tx, project.id);
        const [target] = await tx
          .select({ role: memberships.role })
          .from(memberships)
          .where(and(eq(memberships.projectId, project.id), eq(memberships.userId, userId)));
        if (!target || !isRole(target.role)) throw new ApiError(404, "member_not_found");
        const code = checkMemberChange({
          actorId: actor.id,
          actorIsPlatformAdmin: actor.isPlatformAdmin,
          actorRole: c.get("role"),
          targetUserId: userId,
          targetRole: target.role,
          newRole: null,
          ownerCount,
        });
        if (code) throw new ApiError(403, code);
        await tx
          .delete(memberships)
          .where(and(eq(memberships.projectId, project.id), eq(memberships.userId, userId)));
        await audit(tx, {
          actorId: actor.id,
          projectId: project.id,
          action: "member.removed",
          target: userId,
          metadata: { role: target.role },
        });
      });
      return c.json({ ok: true as const });
    },
  );
