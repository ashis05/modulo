import { and, eq, inArray, sql } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import type {
  BackupPrefixMovePayload,
  CfAccountPayload,
  DatabasePayload,
} from "../../shared/contracts";
import { audit } from "../audit";
import { cfAccounts, databases, db, jobs, projectBackupTargets, type Tx } from "../db";
import { input } from "../http";
import { type Env, requirePlatformAdmin } from "../middleware";
import { ApiError } from "../rules";
import { normalisePrefix } from "./backups";

// Admin maintenance: three one-off jobs that move existing state to other
// names. Each is queued by a platform admin only (the agent re-checks the
// requester's role), one object at a time, and the agent does the work: the panel
// only writes the job row. None of them is part of a project role.

const idParam = z.object({ id: z.string().uuid() });

// An open job of this type for the same payload field, so a double click queues one.
async function hasOpenJob(tx: Tx, type: string, field: string, value: string): Promise<boolean> {
  const rows = await tx
    .select({ id: jobs.id })
    .from(jobs)
    .where(
      and(
        eq(jobs.type, type),
        sql`${jobs.payload}->>${field} = ${value}`,
        inArray(jobs.status, ["queued", "running"]),
      ),
    )
    .limit(1);
  return rows.length > 0;
}

const moveBody = z.object({
  scope: z.enum(["project", "system"]),
  projectId: z.string().uuid().optional(),
  toPrefix: z.string().max(130),
});

export const adminMoves = new Hono<Env>()
  // database_rename: one database to the configured name family and role family.
  .post(
    "/admin/databases/:id/rename",
    requirePlatformAdmin(),
    input("param", idParam),
    async (c) => {
      const user = c.get("user");
      const { id } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const [row] = await tx
          .select({
            id: databases.id,
            slug: databases.slug,
            projectId: databases.projectId,
            status: databases.status,
            hasSecrets: sql<boolean>`${databases.sealedPassword} is not null`,
          })
          .from(databases)
          .where(eq(databases.id, id))
          .for("update");
        if (!row) throw new ApiError(404, "not_found");
        if (!["ready", "error", "renaming"].includes(row.status) || !row.hasSecrets) {
          throw new ApiError(409, "not_renamable");
        }
        if (await hasOpenJob(tx, "database_rename", "database_id", row.id)) {
          throw new ApiError(409, "rename_in_progress");
        }
        const payload: DatabasePayload = { database_id: row.id };
        await tx.insert(jobs).values({
          type: "database_rename",
          payload,
          projectId: row.projectId,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: row.projectId,
          action: "database.rename_requested",
          target: row.slug,
        });
      });
      return c.json({ queued: true as const }, 202);
    },
  )
  // cf_tunnel_rename: the tunnel of one connected Cloudflare account.
  .post(
    "/admin/cloudflare-accounts/:id/rename-tunnel",
    requirePlatformAdmin(),
    input("param", idParam),
    async (c) => {
      const user = c.get("user");
      const { id } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const [row] = await tx
          .select({ id: cfAccounts.id, projectId: cfAccounts.projectId, status: cfAccounts.status })
          .from(cfAccounts)
          .where(eq(cfAccounts.id, id))
          .for("update");
        if (!row) throw new ApiError(404, "not_found");
        if (row.status !== "connected") throw new ApiError(409, "not_connected");
        if (await hasOpenJob(tx, "cf_tunnel_rename", "cf_account_id", row.id)) {
          throw new ApiError(409, "rename_in_progress");
        }
        const payload: CfAccountPayload = { cf_account_id: row.id };
        await tx.insert(jobs).values({
          type: "cf_tunnel_rename",
          payload,
          projectId: row.projectId,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: row.projectId,
          action: "cloudflare.tunnel_rename_requested",
          target: row.id,
        });
      });
      return c.json({ queued: true as const }, 202);
    },
  )
  // backup_prefix_move: copy one target's objects to a new prefix, then switch.
  .post(
    "/admin/backups/prefix-move",
    requirePlatformAdmin(),
    input("json", moveBody),
    async (c) => {
      const user = c.get("user");
      const body = c.req.valid("json");
      const toPrefix = normalisePrefix(body.toPrefix);
      if (!toPrefix || body.toPrefix.trim() === "") throw new ApiError(400, "invalid_prefix");
      if (body.scope === "project" && !body.projectId) throw new ApiError(400, "invalid_project");
      await db().transaction(async (tx) => {
        if (body.scope === "project") {
          const [t] = await tx
            .select({ projectId: projectBackupTargets.projectId })
            .from(projectBackupTargets)
            .where(eq(projectBackupTargets.projectId, body.projectId as string));
          if (!t) throw new ApiError(404, "not_found");
        }
        // One move at a time, whatever the target: they all share the one-backup-at-a-time gate.
        const open = await tx
          .select({ id: jobs.id })
          .from(jobs)
          .where(
            and(eq(jobs.type, "backup_prefix_move"), inArray(jobs.status, ["queued", "running"])),
          )
          .limit(1);
        if (open.length > 0) throw new ApiError(409, "move_in_progress");
        const payload: BackupPrefixMovePayload = {
          scope: body.scope,
          ...(body.projectId ? { project_id: body.projectId } : {}),
          to_prefix: toPrefix,
        };
        await tx.insert(jobs).values({
          type: "backup_prefix_move",
          payload,
          projectId: body.scope === "project" ? (body.projectId as string) : null,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: body.scope === "project" ? (body.projectId as string) : null,
          action: "backup.prefix_move_requested",
          target: body.scope,
          metadata: { to: toPrefix },
        });
      });
      return c.json({ queued: true as const }, 202);
    },
  );
