import { and, desc, eq, inArray, sql } from "drizzle-orm";
import { alias } from "drizzle-orm/pg-core";
import { Hono } from "hono";
import { z } from "zod";
import type { ChangeApplyPayload, PlanItem } from "../../shared/contracts";
import { lockAppQueue } from "../app-lock";
import { audit } from "../audit";
import { isReleaseKind, requestFreshness, STALE_MESSAGE, type StaleReason } from "../change-fresh";
import { presentPlan } from "../crate-plan";
import { apps, changeRequests, configSources, db, githubRepos, jobs, users } from "../db";
import { resolveBranchHead } from "../github/branch-head";
import { branchSchema } from "../github/ref-name";
import { listConnectableRepos } from "../github/user-repos";
import { getUserGithubToken } from "../github/user-token";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan } from "../middleware";
import { can } from "../permissions";
import { ApiError, slugSchema } from "../rules";
import { releaseApprovePreflight } from "./releases";

// The change request API and connected repos. Every id is looked up together with the
// project, so an id from another project is a 404. Responses carry GitHub logins
// and names only, never emails, tokens or secret values.

const STATUSES = ["pending", "applying", "applied", "rejected", "superseded", "failed"] as const;
const MAX_SOURCES_PER_PROJECT = 10;
const MAX_LIST = 50;

const idParam = z.object({ slug: z.string(), id: z.uuid() });

const removalSchema = z.discriminatedUnion("action", [
  z.object({ action: z.literal("delete"), confirm: z.string().max(100) }),
  z.object({ action: z.literal("keep") }),
]);
const approveInput = z.object({
  // Required for an undo or restore request (checked below): the app's slug, typed.
  confirmName: z.string().max(100).optional(),
  planHash: z.string().regex(/^[0-9a-f]{64}$/),
  removals: z
    .record(slugSchema, removalSchema)
    .refine((r) => Object.keys(r).length <= 256, "Too many removals")
    .optional(),
});
const connectInput = z.object({
  repoId: z.number().int().positive(),
  branch: branchSchema,
});

const requester = alias(users, "requester");
const decider = alias(users, "decider");

const changeColumns = {
  id: changeRequests.id,
  kind: changeRequests.kind,
  status: changeRequests.status,
  appId: changeRequests.appId,
  appSlug: apps.slug,
  repoId: changeRequests.repoId,
  repoFullName: githubRepos.fullName,
  branch: changeRequests.branch,
  commitSha: changeRequests.commitSha,
  commitMessage: changeRequests.commitMessage,
  sourceDeploymentId: changeRequests.sourceDeploymentId,
  requestedByLogin: requester.login,
  pusherLogin: changeRequests.pusherLogin,
  plan: changeRequests.plan,
  planHash: changeRequests.planHash,
  decidedByLogin: decider.login,
  decidedAt: changeRequests.decidedAt,
  decisionInput: changeRequests.decisionInput,
  error: changeRequests.error,
  createdAt: changeRequests.createdAt,
  updatedAt: changeRequests.updatedAt,
};

function changeQuery() {
  return db()
    .select(changeColumns)
    .from(changeRequests)
    .leftJoin(apps, eq(apps.id, changeRequests.appId))
    .leftJoin(githubRepos, eq(githubRepos.repoId, changeRequests.repoId))
    .leftJoin(requester, eq(requester.id, changeRequests.requestedBy))
    .leftJoin(decider, eq(decider.id, changeRequests.decidedBy));
}

type ChangeRow = Awaited<ReturnType<typeof changeQuery>>[number];

// The plan column is jsonb: typed here once, as the contract says it holds PlanItems.
const present = (r: ChangeRow) => ({
  ...r,
  plan: presentPlan(r.plan as PlanItem[]),
  decisionInput: r.decisionInput as { removals?: Record<string, "delete" | "keep"> },
});

const sourceColumns = {
  id: configSources.id,
  repoId: configSources.repoId,
  repoFullName: githubRepos.fullName,
  branch: configSources.branch,
  status: configSources.status,
  problems: configSources.problems,
  lastCommitSha: configSources.lastCommitSha,
  lastSyncedAt: configSources.lastSyncedAt,
  connectedByLogin: users.login,
  createdAt: configSources.createdAt,
};

const sourceQuery = () =>
  db()
    .select(sourceColumns)
    .from(configSources)
    .innerJoin(githubRepos, eq(githubRepos.repoId, configSources.repoId))
    .leftJoin(users, eq(users.id, configSources.connectedBy));

const presentSource = (r: Awaited<ReturnType<typeof sourceQuery>>[number]) => ({
  ...r,
  problems: r.problems as string[],
});

export const changeRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/changes",
    requireCan("project.view"),
    input("query", z.object({ status: z.enum(STATUSES).optional() })),
    async (c) => {
      const { status } = c.req.valid("query");
      const rows = await changeQuery()
        .where(
          and(
            eq(changeRequests.projectId, c.get("project").id),
            status ? eq(changeRequests.status, status) : undefined,
          ),
        )
        .orderBy(desc(changeRequests.createdAt), desc(changeRequests.id))
        .limit(MAX_LIST);
      return c.json({ changes: rows.map(present) });
    },
  )
  .get(
    "/projects/:slug/changes/:id",
    requireCan("project.view"),
    input("param", idParam),
    async (c) => {
      const [row] = await changeQuery().where(
        and(
          eq(changeRequests.id, c.req.valid("param").id),
          eq(changeRequests.projectId, c.get("project").id),
        ),
      );
      if (!row) return c.json({ error: "not_found" as const }, 404);
      // What would replace what: only a waiting request is compared with what runs now.
      const fresh = await requestFreshness(db(), row);
      const waiting = row.status === "pending";
      return c.json({
        change: {
          ...present(row),
          freshness: {
            live: fresh.live,
            source: fresh.source,
            outOfDate: waiting ? fresh.staleReason : null,
            olderThanLive: waiting && fresh.olderThanLive,
          },
        },
      });
    },
  )
  .post(
    "/projects/:slug/changes/:id/approve",
    requireCan("deploy.approve"),
    input("param", idParam),
    input("json", approveInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { id } = c.req.valid("param");
      const body = c.req.valid("json");

      const stale = await db().transaction(async (tx): Promise<StaleReason | null> => {
        // An undo or restore takes the app's queue lock first, the same order the filing route
        // uses (app lock, then the request row), so the two can't wait on each other.
        const [pre] = await tx
          .select({ kind: changeRequests.kind, appId: changeRequests.appId })
          .from(changeRequests)
          .where(and(eq(changeRequests.id, id), eq(changeRequests.projectId, project.id)));
        if (pre?.appId && isReleaseKind(pre.kind)) await lockAppQueue(tx, pre.appId);
        // Row lock: two approvals queue up here; the second sees `applying`.
        const [row] = await tx
          .select({
            appId: changeRequests.appId,
            sourceDeploymentId: changeRequests.sourceDeploymentId,
            createdAt: changeRequests.createdAt,
            status: changeRequests.status,
            planHash: changeRequests.planHash,
            plan: changeRequests.plan,
            kind: changeRequests.kind,
            releaseSnapshotId: changeRequests.releaseSnapshotId,
          })
          .from(changeRequests)
          .where(and(eq(changeRequests.id, id), eq(changeRequests.projectId, project.id)))
          .for("update");
        if (!row) throw new ApiError(404, "not_found");
        // The role is read again here: the check in requireCan() was before this lock.
        if (!(await can(tx, user, project.id, "deploy.approve"))) {
          throw new ApiError(403, "forbidden", { needs: "admin" });
        }
        if (row.status !== "pending") throw new ApiError(409, "not_pending");
        if (row.planHash !== body.planHash) throw new ApiError(409, "plan_changed");
        const plan = row.plan as PlanItem[];
        if (plan.some((i) => i.type === "problem")) throw new ApiError(409, "plan_has_problems");

        // An old build or redeploy must not put older code back. It is closed (superseded,
        // with the reason) and nothing else is written; the 409 goes out after the commit.
        // A rollback is always allowed. The agent checks the same when it applies.
        const fresh = await requestFreshness(tx, row);
        if (fresh.staleReason) {
          await tx
            .update(changeRequests)
            .set({
              status: "superseded",
              error: STALE_MESSAGE[fresh.staleReason],
              decidedBy: user.id,
              decidedAt: new Date(),
              updatedAt: new Date(),
            })
            .where(
              and(
                eq(changeRequests.id, id),
                eq(changeRequests.projectId, project.id),
                eq(changeRequests.status, "pending"),
              ),
            );
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "change.stale",
            target: id,
            metadata: { kind: row.kind, reason: fresh.staleReason },
          });
          return fresh.staleReason;
        }

        // An undo or restore: ask for the app's name, then run the filing route's checks again.
        if (isReleaseKind(row.kind)) {
          const [app] = row.appId
            ? await tx.select({ slug: apps.slug }).from(apps).where(eq(apps.id, row.appId))
            : [];
          if (!app) throw new ApiError(409, "app_deleting");
          if (body.confirmName !== app.slug) throw new ApiError(422, "wrong_name");
          await releaseApprovePreflight(tx, {
            kind: row.kind,
            appId: row.appId as string,
            projectId: project.id,
            snapshotId: row.releaseSnapshotId,
          });
        }

        const removed = plan.filter((i) => i.type === "app_remove").map((i) => i.app ?? "");
        const given = body.removals ?? {};
        const has = (a: string) => Object.hasOwn(given, a);
        const missing = removed.filter((a) => !has(a));
        const unknown = Object.keys(given).filter((a) => !removed.includes(a));
        const mismatch = removed.filter((a) => {
          const g = has(a) ? given[a] : undefined;
          return g?.action === "delete" && g.confirm !== a;
        });
        if (missing.length || unknown.length || mismatch.length) {
          throw new ApiError(422, "removals_incomplete", { missing, unknown, mismatch });
        }
        // Own keys only, so a slug like "constructor" is stored as itself.
        const removals: Record<string, "delete" | "keep"> = Object.create(null);
        for (const a of removed) {
          Object.defineProperty(removals, a, {
            value: given[a]?.action === "delete" ? "delete" : "keep",
            enumerable: true,
            writable: true,
            configurable: true,
          });
        }

        // Compare-and-set: only a pending request with this exact plan moves on.
        const moved = await tx
          .update(changeRequests)
          .set({
            status: "applying",
            decidedBy: user.id,
            decidedAt: new Date(),
            decisionInput: { removals },
            updatedAt: new Date(),
          })
          .where(
            and(
              eq(changeRequests.id, id),
              eq(changeRequests.projectId, project.id),
              eq(changeRequests.status, "pending"),
              eq(changeRequests.planHash, body.planHash),
            ),
          )
          .returning({ id: changeRequests.id });
        if (moved.length === 0) throw new ApiError(409, "not_pending");

        const payload: ChangeApplyPayload = { request_id: id, plan_hash: body.planHash };
        await tx.insert(jobs).values({
          type: "change_apply",
          payload,
          projectId: project.id,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "change.approve",
          target: id,
          metadata: {
            kind: row.kind,
            planHash: body.planHash,
            removals: Object.keys(removals).length ? removals : undefined,
          },
        });
        return null;
      });
      if (stale) {
        throw new ApiError(409, "request_stale", { reason: stale, message: STALE_MESSAGE[stale] });
      }
      return c.json({ id, status: "applying" as const }, 202);
    },
  )
  .post(
    "/projects/:slug/changes/:id/reject",
    requireCan("deploy.approve"),
    input("param", idParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { id } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const moved = await tx
          .update(changeRequests)
          .set({
            status: "rejected",
            decidedBy: user.id,
            decidedAt: new Date(),
            updatedAt: new Date(),
          })
          .where(
            and(
              eq(changeRequests.id, id),
              eq(changeRequests.projectId, project.id),
              eq(changeRequests.status, "pending"),
            ),
          )
          .returning({ kind: changeRequests.kind });
        const [done] = moved;
        if (!done) {
          const [exists] = await tx
            .select({ id: changeRequests.id })
            .from(changeRequests)
            .where(and(eq(changeRequests.id, id), eq(changeRequests.projectId, project.id)));
          throw new ApiError(exists ? 409 : 404, exists ? "not_pending" : "not_found");
        }
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "change.reject",
          target: id,
          metadata: { kind: done.kind },
        });
      });
      return c.json({ id, status: "rejected" as const });
    },
  )
  .get("/projects/:slug/config-sources", requireCan("project.view"), async (c) => {
    const rows = await sourceQuery()
      .where(eq(configSources.projectId, c.get("project").id))
      .orderBy(configSources.createdAt);
    return c.json({ sources: rows.map(presentSource) });
  })
  .post(
    "/projects/:slug/config-sources",
    requireCan("app.manage"),
    input("json", connectInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");
      // Connecting makes the pushes of this repo apply without a click for admins, so it
      // needs the approver's permission as well.
      if (!(await can(db(), user, project.id, "deploy.approve"))) {
        return c.json({ error: "forbidden" as const, needs: "admin" as const }, 403);
      }
      // The same check as creating an app: a repoId from the client is never trusted.
      const token = await getUserGithubToken(user.id, c.req.raw.headers);
      const repos = await listConnectableRepos(user.id, token, project.id);
      const repo = repos.find((r) => r.repoId === body.repoId);
      if (!repo) throw new ApiError(400, "repo_not_available");
      // The branch head, the way a manual build gets its commit.
      const head = await resolveBranchHead(token, repo.fullName, body.branch);

      try {
        const created = await db().transaction(async (tx) => {
          const [n] = await tx
            .select({ n: sql<number>`count(*)::int` })
            .from(configSources)
            .where(eq(configSources.projectId, project.id));
          if ((n?.n ?? 0) >= MAX_SOURCES_PER_PROJECT) throw new ApiError(409, "too_many_sources");
          const [row] = await tx
            .insert(configSources)
            .values({
              projectId: project.id,
              repoId: body.repoId,
              branch: body.branch,
              connectedBy: user.id,
            })
            .returning({ id: configSources.id });
          if (!row) throw new Error("config source insert returned no row");
          // A system job: no requester, no delivery. The person is connected_by.
          await tx.insert(jobs).values({
            type: "config_sync",
            payload: { config_source_id: row.id, commit_sha: head.sha },
            projectId: project.id,
          });
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "config_source.connect",
            target: repo.fullName,
            metadata: { repoId: body.repoId, branch: body.branch, commit: head.sha },
          });
          return row;
        });
        return c.json({ id: created.id, status: "waiting" as const }, 201);
      } catch (err) {
        // The unique index decides. The answer never says which project holds the repo.
        if (isUniqueViolation(err)) throw new ApiError(409, "repo_already_connected");
        throw err;
      }
    },
  )
  .delete(
    "/projects/:slug/config-sources/:id",
    requireCan("app.manage"),
    input("param", idParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { id } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const [src] = await tx
          .select({ repoId: configSources.repoId, branch: configSources.branch })
          .from(configSources)
          .where(and(eq(configSources.id, id), eq(configSources.projectId, project.id)))
          .for("update");
        if (!src) throw new ApiError(404, "not_found");
        // Its waiting push request can no longer be applied as a file change.
        const superseded = await tx
          .update(changeRequests)
          .set({
            status: "superseded",
            error: "the repo was disconnected",
            updatedAt: new Date(),
          })
          .where(
            and(
              eq(changeRequests.projectId, project.id),
              eq(changeRequests.configSourceId, id),
              eq(changeRequests.kind, "push"),
              inArray(changeRequests.status, ["pending"]),
            ),
          )
          .returning({ id: changeRequests.id });
        // Apps and links keep their values; the database frees their fields.
        await tx
          .delete(configSources)
          .where(and(eq(configSources.id, id), eq(configSources.projectId, project.id)));
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "config_source.disconnect",
          target: id,
          metadata: { repoId: src.repoId, branch: src.branch, superseded: superseded.length },
        });
      });
      return c.json({ ok: true as const });
    },
  );
