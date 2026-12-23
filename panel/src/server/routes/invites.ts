import { and, eq, isNull, sql } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import { audit } from "../audit";
import { accessRules, db, memberships, projectInvites, users } from "../db";
import { checkAccess, type Rule } from "../gate";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan } from "../middleware";
import { isRole } from "../permissions";
import { ApiError, checkGrant, inviteeRefusal, loginSchema, roleSchema } from "../rules";

const inviteInput = z.object({ login: loginSchema, role: roleSchema });
const pending = and(isNull(projectInvites.acceptedAt), isNull(projectInvites.revokedAt));

export const invites = new Hono<Env>()
  .get("/projects/:slug/invites", requireCan("member.manage"), async (c) => {
    const rows = await db()
      .select({
        id: projectInvites.id,
        login: projectInvites.githubLogin,
        role: projectInvites.role,
        createdAt: projectInvites.createdAt,
        invitedBy: users.login,
      })
      .from(projectInvites)
      .leftJoin(users, eq(users.id, projectInvites.invitedBy))
      .where(and(eq(projectInvites.projectId, c.get("project").id), pending))
      .orderBy(projectInvites.createdAt);
    return c.json({ invites: rows });
  })
  // Invite a GitHub login. Refused if the gate would refuse that login. If
  // they already have an account here, they become a member straight away
  // (signin.ts acceptInvites does the same for people who sign in later).
  .post(
    "/projects/:slug/invites",
    requireCan("member.manage"),
    input("json", inviteInput),
    async (c) => {
      const project = c.get("project");
      const actor = c.get("user");
      const { login, role } = c.req.valid("json");
      const grant = checkGrant(c.get("role"), actor.isPlatformAdmin, role);
      if (grant) return c.json({ error: grant }, 403);

      try {
        const out = await db().transaction(async (tx) => {
          const [existing] = await tx
            .select({ id: users.id })
            .from(users)
            .where(sql`lower(${users.login}) = ${login}`);

          // Known user: the full gate (login and verified emails). Unknown
          // login: only login rules can match.
          let refusal: string | null;
          if (existing) {
            const access = await checkAccess(tx, existing.id);
            refusal = access === "allowed" ? null : access;
          } else {
            const rules: Rule[] = await tx
              .select({
                kind: accessRules.kind,
                matchType: accessRules.matchType,
                value: accessRules.value,
              })
              .from(accessRules)
              .where(eq(accessRules.matchType, "github_login"))
              .then((rs) => rs.filter((r) => r.kind === "allow" || r.kind === "block") as Rule[]);
            refusal = inviteeRefusal(login, rules);
          }
          if (refusal) throw new ApiError(409, "invitee_refused", { reason: refusal });

          if (existing) {
            const [already] = await tx
              .select({ id: memberships.id })
              .from(memberships)
              .where(
                and(eq(memberships.projectId, project.id), eq(memberships.userId, existing.id)),
              );
            if (already) throw new ApiError(409, "already_member");
            await tx
              .insert(memberships)
              .values({ projectId: project.id, userId: existing.id, role });
            await audit(tx, {
              actorId: actor.id,
              projectId: project.id,
              action: "member.added",
              target: existing.id,
              metadata: { login, role },
            });
            return { status: "added" as const, userId: existing.id };
          }

          const [inv] = await tx
            .insert(projectInvites)
            .values({ projectId: project.id, githubLogin: login, role, invitedBy: actor.id })
            .returning({ id: projectInvites.id });
          if (!inv) throw new Error("invite insert returned no row");
          await audit(tx, {
            actorId: actor.id,
            projectId: project.id,
            action: "invite.created",
            target: inv.id,
            metadata: { login, role },
          });
          return { status: "pending" as const, inviteId: inv.id };
        });
        return c.json(out, 201);
      } catch (err) {
        if (isUniqueViolation(err)) throw new ApiError(409, "already_invited");
        throw err;
      }
    },
  )
  .delete(
    "/projects/:slug/invites/:id",
    requireCan("member.manage"),
    input("param", z.object({ id: z.uuid() })),
    async (c) => {
      const project = c.get("project");
      const actor = c.get("user");
      const { id } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const [inv] = await tx
          .select({ login: projectInvites.githubLogin, role: projectInvites.role })
          .from(projectInvites)
          .where(and(eq(projectInvites.id, id), eq(projectInvites.projectId, project.id), pending));
        if (!inv) throw new ApiError(404, "invite_not_found");
        // An owner invite can only be revoked by an owner, like granting it.
        const grant = checkGrant(
          c.get("role"),
          actor.isPlatformAdmin,
          isRole(inv.role) ? inv.role : "viewer",
        );
        if (grant) throw new ApiError(403, grant);
        await tx
          .update(projectInvites)
          .set({ revokedAt: new Date() })
          .where(eq(projectInvites.id, id));
        await audit(tx, {
          actorId: actor.id,
          projectId: project.id,
          action: "invite.revoked",
          target: id,
          metadata: { login: inv.login, role: inv.role },
        });
      });
      return c.json({ ok: true as const });
    },
  );
