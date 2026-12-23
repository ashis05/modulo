import { and, asc, desc, eq, gt, isNull } from "drizzle-orm";
import { Hono } from "hono";
import { streamSSE } from "hono/streaming";
import { z } from "zod";
import type { DeleteAppPayload } from "../../shared/contracts";
import { deploymentColumns } from "../app-live";
import { audit } from "../audit";
import { apps, builds, db, deploymentLogLines, deployments, jobs, users } from "../db";
import { gatedDeploy } from "../deploy-gate";
import { deployLogHub, MAX_STREAMS } from "../github/log-hub";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { limit } from "../ratelimit";
import { ApiError, slugSchema } from "../rules";
import { findApp } from "./apps";

const BATCH = 500;
const KEEPALIVE_MS = 15_000;
const FINISHED = new Set(["live", "superseded", "failed", "cancelled"]);
// A deployment's log is complete once it is no longer queued or deploying.
// "live" counts: the lines are all written before it is marked live.

const lastEventId = z.coerce.number().int().min(-1).max(2_147_483_647);
const appParam = z.object({ slug: z.string(), app: slugSchema });
const idParam = appParam.extend({ id: z.uuid() });

const listColumns = {
  ...deploymentColumns,
  requestedByLogin: users.login,
  imageAvailable: isNull(builds.imagePrunedAt),
  // The build's own run window. The deployment's started/finished times are the deploy's, and a
  // superseded deployment's finished_at is when the next one replaced it (hours or days later).
  buildStartedAt: builds.startedAt,
  buildFinishedAt: builds.finishedAt,
};

async function getDeployment(appId: string, id: string) {
  const [row] = await db()
    .select(listColumns)
    .from(deployments)
    .innerJoin(builds, eq(builds.id, deployments.buildId))
    .leftJoin(users, eq(users.id, deployments.requestedBy))
    .where(and(eq(deployments.id, id), eq(deployments.appId, appId)));
  return row ?? null;
}

export const deploymentRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/apps/:app/deployments",
    requireCan("project.view"),
    input("param", appParam),
    async (c) => {
      const found = await findApp(c.get("project").id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const rows = await db()
        .select(listColumns)
        .from(deployments)
        .innerJoin(builds, eq(builds.id, deployments.buildId))
        .leftJoin(users, eq(users.id, deployments.requestedBy))
        .where(eq(deployments.appId, found.id))
        .orderBy(desc(deployments.createdAt))
        .limit(50);
      return c.json({ deployments: rows, currentDeploymentId: found.currentDeploymentId });
    },
  )
  // Redeploy: the current live image again, with the current env vars.
  .post(
    "/projects/:slug/apps/:app/deployments",
    requireCan("deploy.trigger"),
    limit("build", "user"),
    limit("build-project", "project"),
    input("param", appParam),
    input("json", z.object({ action: z.literal("redeploy") })),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const result = await db().transaction(async (tx) => {
        if (found.status !== "active") throw new ApiError(409, "app_deleting");
        const [cur] = found.currentDeploymentId
          ? await tx
              .select()
              .from(deployments)
              .where(
                and(eq(deployments.id, found.currentDeploymentId), eq(deployments.status, "live")),
              )
          : [];
        if (!cur) throw new ApiError(409, "nothing_to_redeploy");
        const r = await gatedDeploy(tx, {
          actor: user,
          project,
          app: found,
          spec: {
            kind: "redeploy",
            source: {
              id: cur.id,
              buildId: cur.buildId,
              imageRef: cur.imageRef,
              commitSha: cur.commitSha,
              commitMessage: cur.commitMessage,
            },
          },
        });
        if (r.mode === "direct") {
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "deploy.redeploy",
            target: found.slug,
            metadata: { deploymentId: r.id, fromDeploymentId: cur.id },
          });
        }
        return r;
      });
      if (result.mode === "requested") {
        return c.json({ requested: true as const, changeId: result.changeId }, 202);
      }
      const id = result.id;
      return c.json({ id }, 201);
    },
  )
  .get(
    "/projects/:slug/apps/:app/deployments/:id",
    requireCan("project.view"),
    input("param", idParam),
    async (c) => {
      const { app, id } = c.req.valid("param");
      const found = await findApp(c.get("project").id, app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const row = await getDeployment(found.id, id);
      if (!row) return c.json({ error: "not_found" as const }, 404);
      return c.json(row);
    },
  )
  // Promote: run an earlier deployment's image again (trigger "rollback").
  .post(
    "/projects/:slug/apps/:app/deployments/:id/promote",
    requireCan("deploy.trigger"),
    limit("build", "user"),
    limit("build-project", "project"),
    input("param", idParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { app, id } = c.req.valid("param");
      const found = await findApp(project.id, app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const result = await db().transaction(async (tx) => {
        if (found.status !== "active") throw new ApiError(409, "app_deleting");
        const [row] = await tx
          .select({
            id: deployments.id,
            buildId: deployments.buildId,
            imageRef: deployments.imageRef,
            commitSha: deployments.commitSha,
            commitMessage: deployments.commitMessage,
            liveAt: deployments.liveAt,
            pruned: builds.imagePrunedAt,
          })
          .from(deployments)
          .innerJoin(builds, eq(builds.id, deployments.buildId))
          .where(and(eq(deployments.id, id), eq(deployments.appId, found.id)));
        if (!row) throw new ApiError(404, "not_found");
        // Only a deployment that actually went live can be promoted.
        if (!row.liveAt) throw new ApiError(400, "never_live");
        if (row.pruned) throw new ApiError(409, "image_pruned");
        const r = await gatedDeploy(tx, {
          actor: user,
          project,
          app: found,
          spec: {
            kind: "rollback",
            source: {
              id: row.id,
              buildId: row.buildId,
              imageRef: row.imageRef,
              commitSha: row.commitSha,
              commitMessage: row.commitMessage,
            },
          },
        });
        if (r.mode === "direct") {
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "deploy.promote",
            target: found.slug,
            metadata: { deploymentId: r.id, fromDeploymentId: row.id },
          });
        }
        return r;
      });
      if (result.mode === "requested") {
        return c.json({ requested: true as const, changeId: result.changeId }, 202);
      }
      const newId = result.id;
      return c.json({ id: newId }, 201);
    },
  )
  // The panel never touches Docker: it marks the app and queues the job.
  .delete(
    "/projects/:slug/apps/:app",
    requireCan("app.manage"),
    input("param", appParam),
    input("json", z.object({ confirm: z.string() })),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      if (c.req.valid("json").confirm !== found.slug) {
        return c.json({ error: "confirmation_mismatch" as const }, 400);
      }
      await db().transaction(async (tx) => {
        const marked = await tx
          .update(apps)
          .set({ status: "deleting", updatedAt: new Date() })
          .where(and(eq(apps.id, found.id), eq(apps.status, "active")))
          .returning({ id: apps.id });
        if (marked.length === 0) throw new ApiError(409, "app_deleting");
        const payload: DeleteAppPayload = { app_id: found.id };
        await tx.insert(jobs).values({
          type: "delete_app",
          payload,
          projectId: project.id,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "app.delete",
          target: found.slug,
        });
      });
      // A file-owned app is created again by the next push to its repo unless the file drops it.
      return c.json({ ok: true as const, managedByFile: found.configSourceId !== null }, 202);
    },
  )
  .get(
    "/projects/:slug/apps/:app/deployments/:id/logs",
    requireCan("project.view"),
    input("param", idParam),
    async (c) => {
      const { app, id } = c.req.valid("param");
      const found = await findApp(c.get("project").id, app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const [dep] = await db()
        .select({ id: deployments.id })
        .from(deployments)
        .where(and(eq(deployments.id, id), eq(deployments.appId, found.id)));
      if (!dep) return c.json({ error: "not_found" as const }, 404);

      const header = c.req.header("last-event-id");
      const parsed = header === undefined ? null : lastEventId.safeParse(header);
      let last = parsed?.success ? parsed.data : -1;

      if (deployLogHub.open >= MAX_STREAMS) {
        return c.json({ error: "too_many_streams" as const }, 503);
      }
      deployLogHub.open++;
      let released = false;
      const release = () => {
        if (!released) {
          released = true;
          deployLogHub.open--;
        }
      };

      c.header("X-Accel-Buffering", "no");
      return streamSSE(
        c,
        async (stream) => {
          let aborted = false;
          let wakeUp: (() => void) | null = null;
          let pending = false;
          const wake = () => {
            pending = true;
            wakeUp?.();
          };
          let unsubscribe: (() => void) | null = null;
          stream.onAbort(() => {
            aborted = true;
            wakeUp?.();
          });

          try {
            // Subscribe first, then replay: no line falls between the two.
            unsubscribe = await deployLogHub.subscribe(id, wake);

            while (!aborted) {
              pending = false;
              // Status first, then drain: a finished status read before the
              // lines means the drain sees everything.
              const [row] = await db()
                .select({ status: deployments.status, error: deployments.error })
                .from(deployments)
                .where(eq(deployments.id, id));
              if (!row) break;

              for (;;) {
                const lines = await db()
                  .select({
                    seq: deploymentLogLines.seq,
                    ts: deploymentLogLines.ts,
                    line: deploymentLogLines.line,
                  })
                  .from(deploymentLogLines)
                  .where(
                    and(eq(deploymentLogLines.deploymentId, id), gt(deploymentLogLines.seq, last)),
                  )
                  .orderBy(asc(deploymentLogLines.seq))
                  .limit(BATCH);
                for (const l of lines) {
                  if (aborted) return;
                  await stream.writeSSE({
                    id: String(l.seq),
                    data: JSON.stringify({ seq: l.seq, ts: l.ts, line: l.line }),
                  });
                  last = l.seq;
                }
                if (lines.length < BATCH) break;
              }

              if (FINISHED.has(row.status)) {
                await stream.writeSSE({
                  event: "end",
                  data: JSON.stringify({ status: row.status, error: row.error }),
                });
                break;
              }

              if (!pending && !aborted) {
                await new Promise<void>((resolve) => {
                  const timer = setTimeout(resolve, KEEPALIVE_MS);
                  wakeUp = () => {
                    clearTimeout(timer);
                    resolve();
                  };
                });
                wakeUp = null;
                if (!pending && !aborted) await stream.write(": keepalive\n\n");
              }
            }
          } finally {
            unsubscribe?.();
            release();
          }
        },
        async () => {
          release();
        },
      );
    },
  );
