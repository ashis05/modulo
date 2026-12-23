import { createHash } from "node:crypto";
import { and, asc, desc, eq, gt, inArray, lt, sql } from "drizzle-orm";
import { Hono } from "hono";
import { HTTPException } from "hono/http-exception";
import { z } from "zod";
import type {
  DbRequestInput,
  MigrationsApplied,
  PlanItem,
  ReleaseRestorePayload,
  ReleaseRollbackPayload,
} from "../../shared/contracts";
import { lockAppQueue } from "../app-lock";
import { audit } from "../audit";
import {
  apps,
  builds,
  changeRequests,
  databaseLinks,
  databases,
  db,
  dbRequests,
  deploymentLogLines,
  deployments,
  jobs,
  releaseLogLines,
  releaseRuns,
  releaseSnapshots,
  type Tx,
  users,
} from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan } from "../middleware";
import { can } from "../permissions";
import { limit } from "../ratelimit";
import { ApiError, slugSchema } from "../rules";
import { seal } from "../seal";
import { databaseSlug } from "./databases";
import {
  browserTuning,
  cancelMine,
  type Delivery,
  MAX_OPEN_PER_USER,
  noStore,
  STALE_OPEN_MINUTES,
  take,
} from "./db-browser";
import { dbHub } from "./db-hub";
import { dropResultKey, heldKeyCount, MAX_KEYS, newResultKey } from "./dbresult";

// What a database says it has applied. The route goes through the
// database browser's request, long-poll and open path: the request is sealed to the
// agent, the answer is sealed to a per-request key only this process holds, and it is
// handed to the requester once. The agent runs only constant SQL on the bookkeeping
// tables of known migration tools (agent/internal/migreader); nothing here carries SQL.
// Needs database.read: it reads from the user's database. Every error is a fixed code.

const appParam = z.object({ slug: z.string(), app: slugSchema });
const reqParam = appParam.extend({ id: z.uuid() });
const query = z.object({ database: databaseSlug.optional() });

/** The 200 body: the database that was read and what it says. */
export type MigrationsAppliedResponse = {
  database: string;
  applied: MigrationsApplied;
};

type Ctx = import("hono").Context<Env>;

const BASE = "/projects/:slug/apps/:app/migrations/applied";

// The app, in the URL's project. Anything else is the same 404 as one that does not exist.
async function appOf(c: Ctx): Promise<{ id: string; slug: string } | null> {
  const [a] = await db()
    .select({ id: apps.id, slug: apps.slug })
    .from(apps)
    .where(and(eq(apps.projectId, c.get("project").id), eq(apps.slug, c.req.param("app") ?? "")));
  return a ?? null;
}

// The databases linked to the app: only Postgres, in the same project (the link row says so).
async function linkedPostgres(appId: string, projectId: string) {
  return db()
    .select({ id: databases.id, slug: databases.slug, status: databases.status })
    .from(databaseLinks)
    .innerJoin(databases, eq(databases.id, databaseLinks.databaseId))
    .where(
      and(
        eq(databaseLinks.appId, appId),
        eq(databaseLinks.projectId, projectId),
        eq(databases.projectId, projectId),
        eq(databases.kind, "postgres"),
      ),
    )
    .orderBy(databases.slug);
}

function respond(c: Ctx, id: string, database: string, d: Delivery) {
  switch (d.kind) {
    case "done": {
      const applied = d.body.migrations;
      // An answer with no migrations part is an error body (the database refused or failed).
      if (!applied) return c.json({ error: "unreadable" as const }, 422);
      const out: MigrationsAppliedResponse = { database, applied };
      return c.json(out, 200);
    }
    case "failed":
      return c.json({ error: d.code }, 422);
    case "pending":
      return c.json({ id, status: d.status }, 202);
    case "gone":
      return c.json({ error: "not_found" as const }, 404);
  }
}

async function submit(c: Ctx) {
  const user = c.get("user");
  const project = c.get("project");
  const app = await appOf(c);
  if (!app) return c.json({ error: "not_found" as const }, 404);

  const wanted = c.req.query("database");
  const linked = await linkedPostgres(app.id, project.id);
  if (linked.length === 0) return c.json({ error: "no_database" as const }, 409);
  const d = wanted
    ? linked.find((l) => l.slug === wanted)
    : linked.length === 1
      ? linked[0]
      : undefined;
  if (wanted && !d) return c.json({ error: "not_found" as const }, 404);
  if (!d)
    return c.json(
      { error: "database_required" as const, databases: linked.map((l) => l.slug) },
      409,
    );
  if (d.status !== "ready") return c.json({ error: "db_unreachable" as const }, 409);
  if (heldKeyCount() >= MAX_KEYS) return c.json({ error: "busy" as const }, 503);

  const key = await newResultKey();
  const body: DbRequestInput = { op: "migrations.read", result_key: key.resultKey, app: app.id };
  let sealed: Awaited<ReturnType<typeof seal>>;
  try {
    sealed = await seal(JSON.stringify(body));
  } catch (e) {
    key.discard();
    if (e instanceof ApiError) return c.json({ error: "not_configured" as const }, 503);
    throw e;
  }

  let created: { id: string } | "too_many";
  let heldId: string | undefined;
  try {
    created = await db().transaction(async (tx) => {
      // Serialise this user's submissions so the cap cannot be raced past (same lock as the browser).
      await tx.execute(
        sql`select pg_advisory_xact_lock(hashtextextended(${`dbreq:${user.id}`}, 0))`,
      );
      const [open] = await tx
        .select({ n: sql<number>`count(*)::int` })
        .from(dbRequests)
        .where(
          and(
            eq(dbRequests.userId, user.id),
            inArray(dbRequests.status, ["queued", "running"]),
            sql`${dbRequests.createdAt} > now() - make_interval(mins => ${STALE_OPEN_MINUTES})`,
          ),
        );
      if ((open?.n ?? 0) >= MAX_OPEN_PER_USER) return "too_many" as const;
      const [row] = await tx
        .insert(dbRequests)
        .values({
          projectId: project.id,
          databaseId: d.id,
          userId: user.id,
          op: "migrations.read",
          mode: "read",
          sealedInput: Buffer.from(sealed.sealed),
          keyId: sealed.keyId,
        })
        .returning({ id: dbRequests.id });
      if (!row) throw new Error("insert");
      // Hold the result key before the job exists, so nobody queues an answer nobody can open.
      if (!key.hold(row.id, user.id)) throw new ApiError(503, "busy");
      heldId = row.id;
      await tx.insert(jobs).values({
        type: "migrations_read",
        payload: { request_id: row.id },
        projectId: project.id,
        requestedBy: user.id,
      });
      await audit(tx, {
        actorId: user.id,
        projectId: project.id,
        action: "migrations.read",
        target: app.slug,
        metadata: { appId: app.id, databaseId: d.id },
      });
      return row;
    });
  } catch (e) {
    if (heldId) dropResultKey(heldId);
    else key.discard();
    throw e;
  }
  if (created === "too_many") {
    key.discard();
    return c.json({ error: "too_many" as const }, 429);
  }

  // Long poll: wait for the agent's NOTIFY, then deliver in this same response.
  const id = created.id;
  let last: Delivery = { kind: "pending", status: "queued" };
  const signal = c.req.raw.signal;
  await dbHub.waitFor(
    id,
    browserTuning.waitMs,
    async () => {
      last = await take(id, user.id, d.id, project.id);
      return last.kind !== "pending";
    },
    signal,
  );
  if (signal.aborted && last.kind === "pending") {
    await cancelMine(id, user.id, d.id, project.id).catch(() => {});
  }
  return respond(c, id, d.slug, last);
}

const A = "/projects/:slug/apps/:app";

// ---- release runs, snapshots and the two rollback actions ---------------------------------------
//  - Reading runs, logs and snapshot metadata is project.view (release output is redacted when it
//    is written, like deployment logs). A snapshot's file name, hash and key are never returned.
//  - "Undo last migration" and "Restore database" need deploy.trigger (a developer). Someone with
//    deploy.approve starts the action: a queued release_runs row and its job, in one transaction.
//    A developer files a change request (kind release_rollback / release_restore) that waits for an
//    admin; approving it goes through the same /changes/:id/approve route as a build, which queues
//    change_apply, and the agent then creates the run and the job as the approver.
//  - One action per app at a time is the unique index release_runs_one_action; a collision is 409.

const MAX_RUNS = { default: 50, max: 100 } as const;
const LOG_PAGE = 1000;

const runParam = appParam.extend({ id: z.uuid() });
const runsQuery = z.object({
  before: z.uuid().optional(),
  limit: z.coerce.number().int().min(1).max(MAX_RUNS.max).default(MAX_RUNS.default),
});
const logQuery = z.object({
  after: z.coerce.number().int().min(-1).max(2_147_483_647).default(-1),
});
const rollbackInput = z.object({ confirmName: z.string().max(100) });
const restoreInput = z.object({
  confirmName: z.string().max(100),
  snapshotId: z.uuid(),
});

/** One release run as the panel shows it. No output, no command output, only fixed codes. */
export type ReleaseRunView = {
  id: string;
  kind: "release" | "rollback_command" | "restore";
  status: "queued" | "running" | "succeeded" | "failed" | "timed_out" | "cancelled" | "skipped";
  command: string | null;
  commitSha: string | null;
  exitCode: number | null;
  errorCode: string | null;
  deploymentId: string | null;
  snapshotId: string | null;
  requestedByLogin: string | null;
  /** Approved from a member's request. */
  viaRequest: boolean;
  hasLog: boolean;
  startedAt: Date | null;
  finishedAt: Date | null;
  createdAt: Date;
};

export type SnapshotView = {
  id: string;
  kind: "pre_release" | "pre_restore";
  status: "writing" | "ready" | "failed" | "skipped_too_large" | "pruned";
  /** Size of the stored file; null until it is written. */
  bytes: number | null;
  pgMajor: number | null;
  createdAt: Date;
  releaseRunId: string | null;
  database: string;
  /** Every app linked to the database: all of them are stopped by a restore. */
  linkedApps: string[];
  restorable: boolean;
};

export type ReleaseStateView = {
  rollbackCommand: string | null;
  releaseCommand: string | null;
  hasLive: boolean;
  deployInProgress: boolean;
  /** The undo or restore queued or running now. */
  action: { runId: string; kind: ReleaseRunView["kind"]; status: ReleaseRunView["status"] } | null;
  /** Requests from members that wait for an admin. */
  pendingRequests: { id: string; kind: "release_rollback" | "release_restore" }[];
  /** The databases linked to this app (Postgres only), for the restore dialog. */
  databases: string[];
};

export type ReleaseListResponse = {
  runs: ReleaseRunView[];
  /** Pass as `before` for the next page; null on the last. */
  next: string | null;
};
export type ReleaseActionResponse =
  | { runId: string }
  | { requested: true; changeId: string; created: boolean };

const runColumns = {
  id: releaseRuns.id,
  appId: releaseRuns.appId,
  kind: releaseRuns.kind,
  status: releaseRuns.status,
  command: releaseRuns.command,
  commitSha: releaseRuns.commitSha,
  exitCode: releaseRuns.exitCode,
  errorCode: releaseRuns.errorCode,
  deploymentId: releaseRuns.deploymentId,
  snapshotId: releaseRuns.snapshotId,
  requestedByLogin: users.login,
  changeRequestId: releaseRuns.changeRequestId,
  logFromSeq: releaseRuns.logFromSeq,
  startedAt: releaseRuns.startedAt,
  finishedAt: releaseRuns.finishedAt,
  createdAt: releaseRuns.createdAt,
};

function runQuery() {
  return db()
    .select(runColumns)
    .from(releaseRuns)
    .leftJoin(users, eq(users.id, releaseRuns.requestedBy));
}

function presentRun(r: Awaited<ReturnType<typeof runQuery>>[number]): ReleaseRunView {
  return {
    id: r.id,
    kind: r.kind as ReleaseRunView["kind"],
    status: r.status as ReleaseRunView["status"],
    command: r.command,
    commitSha: r.commitSha,
    exitCode: r.exitCode,
    errorCode: r.errorCode,
    deploymentId: r.deploymentId,
    snapshotId: r.snapshotId,
    requestedByLogin: r.requestedByLogin,
    viaRequest: r.changeRequestId !== null,
    // A release's lines are a range of its deployment's log; the others have their own.
    hasLog: r.kind === "release" ? r.logFromSeq !== null : r.status !== "queued",
    startedAt: r.startedAt,
    finishedAt: r.finishedAt,
    createdAt: r.createdAt,
  };
}

async function findRun(c: Ctx, appId: string, id: string) {
  const [r] = await runQuery().where(
    and(
      eq(releaseRuns.id, id),
      eq(releaseRuns.appId, appId),
      eq(releaseRuns.projectId, c.get("project").id),
    ),
  );
  return r ?? null;
}

type FullApp = {
  id: string;
  slug: string;
  status: string;
  currentDeploymentId: string | null;
  releaseCommand: string | null;
  rollbackCommand: string | null;
};

async function fullApp(c: Ctx): Promise<FullApp | null> {
  const [a] = await db()
    .select({
      id: apps.id,
      slug: apps.slug,
      status: apps.status,
      currentDeploymentId: apps.currentDeploymentId,
      releaseCommand: apps.releaseCommand,
      rollbackCommand: apps.rollbackCommand,
    })
    .from(apps)
    .where(and(eq(apps.projectId, c.get("project").id), eq(apps.slug, c.req.param("app") ?? "")));
  return a ?? null;
}

type Q = Pick<Tx, "select">;

async function deployInProgress(q: Q, appId: string): Promise<boolean> {
  const [d] = await q
    .select({ id: deployments.id })
    .from(deployments)
    .where(and(eq(deployments.appId, appId), inArray(deployments.status, ["queued", "deploying"])))
    .limit(1);
  if (d) return true;
  const [b] = await q
    .select({ id: builds.id })
    .from(builds)
    .where(and(eq(builds.appId, appId), inArray(builds.status, ["queued", "running"])))
    .limit(1);
  return !!b;
}

async function hasLiveDeployment(q: Q, app: FullApp): Promise<boolean> {
  if (!app.currentDeploymentId) return false;
  const [d] = await q
    .select({ id: deployments.id })
    .from(deployments)
    .where(
      and(
        eq(deployments.id, app.currentDeploymentId),
        eq(deployments.appId, app.id),
        eq(deployments.status, "live"),
      ),
    );
  return !!d;
}

async function activeAction(q: Q, appId: string) {
  const [a] = await q
    .select({ id: releaseRuns.id, kind: releaseRuns.kind, status: releaseRuns.status })
    .from(releaseRuns)
    .where(
      and(
        eq(releaseRuns.appId, appId),
        sql`${releaseRuns.kind} <> 'release'`,
        inArray(releaseRuns.status, ["queued", "running"]),
      ),
    )
    .limit(1);
  return a ?? null;
}

// The hash a release request is approved against: kind, project, app and snapshot (or empty),
// joined by newlines. The agent compares the hash the approve route stored; it does not recompute.
export function releasePlanHash(o: {
  kind: "release_rollback" | "release_restore";
  projectId: string;
  appId: string;
  snapshotId: string | null;
}): string {
  return createHash("sha256")
    .update([o.kind, o.projectId, o.appId, o.snapshotId ?? ""].join("\n"))
    .digest("hex");
}

const MAX_PENDING_PER_USER = 10;
const MAX_PENDING_PER_PROJECT = 50;

/** Files the waiting request of a member. Same caps and "same ask" rule as deploy-gate. */
async function fileRequest(
  tx: Tx,
  o: {
    actorId: string;
    project: { id: string };
    app: { id: string; slug: string };
    kind: "release_rollback" | "release_restore";
    snapshotId: string | null;
    note: string;
  },
): Promise<{ changeId: string; created: boolean }> {
  const { actorId, project, app, kind, snapshotId } = o;
  await tx.execute(
    sql`select pg_advisory_xact_lock(hashtextextended(${`change:${project.id}`}, 0))`,
  );
  const [same] = await tx
    .select({ id: changeRequests.id, snapshotId: changeRequests.releaseSnapshotId })
    .from(changeRequests)
    .where(
      and(
        eq(changeRequests.appId, app.id),
        eq(changeRequests.kind, kind),
        eq(changeRequests.status, "pending"),
      ),
    )
    .limit(1);
  if (same) {
    if (same.snapshotId === snapshotId) return { changeId: same.id, created: false };
    // The database allows one waiting restore per app; naming another snapshot is not "the same ask".
    throw new ApiError(409, "request_pending", { changeId: same.id });
  }
  const pending = await tx
    .select({ by: changeRequests.requestedBy })
    .from(changeRequests)
    .where(and(eq(changeRequests.projectId, project.id), eq(changeRequests.status, "pending")));
  if (
    pending.length >= MAX_PENDING_PER_PROJECT ||
    pending.filter((p) => p.by === actorId).length >= MAX_PENDING_PER_USER
  ) {
    throw new ApiError(429, "too_many_pending_requests");
  }
  const plan: PlanItem[] = [{ type: "note", app: app.slug, message: o.note }];
  const [row] = await tx
    .insert(changeRequests)
    .values({
      projectId: project.id,
      kind,
      appId: app.id,
      requestedBy: actorId,
      plan,
      planHash: releasePlanHash({ kind, projectId: project.id, appId: app.id, snapshotId }),
      releaseSnapshotId: snapshotId,
    })
    .returning({ id: changeRequests.id });
  if (!row) throw new Error("change request insert returned no row");
  await audit(tx, {
    actorId,
    projectId: project.id,
    action: "change.request",
    target: app.slug,
    metadata: { changeId: row.id, kind, snapshotId: snapshotId ?? undefined },
  });
  return { changeId: row.id, created: true };
}

/** The checks both roles pass before anything is queued or asked. */
async function preflight(tx: Tx, app: FullApp, what: "rollback" | "restore"): Promise<void> {
  if (app.status !== "active") throw new ApiError(409, "app_deleting");
  if (what === "rollback") {
    if (!app.rollbackCommand) throw new ApiError(409, "no_rollback_command");
    if (!(await hasLiveDeployment(tx, app))) throw new ApiError(409, "not_live");
  }
  if (await deployInProgress(tx, app.id)) throw new ApiError(409, "deploy_in_progress");
  if (await activeAction(tx, app.id)) throw new ApiError(409, "action_in_progress");
}

const lockApp = lockAppQueue;

/**
 * Approving a waiting rollback or restore: the same checks the filing route made, run again
 * inside the approve transaction, because things change in the 24 hours a request can wait.
 * Every refusal is a fixed 409 code. The caller holds the app lock and the request row lock.
 */
export async function releaseApprovePreflight(
  tx: Tx,
  o: { kind: string; appId: string; projectId: string; snapshotId: string | null },
): Promise<void> {
  const [app] = await tx
    .select({
      id: apps.id,
      slug: apps.slug,
      status: apps.status,
      currentDeploymentId: apps.currentDeploymentId,
      releaseCommand: apps.releaseCommand,
      rollbackCommand: apps.rollbackCommand,
    })
    .from(apps)
    .where(and(eq(apps.id, o.appId), eq(apps.projectId, o.projectId)));
  if (!app) throw new ApiError(404, "not_found");
  const what = o.kind === "release_rollback" ? "rollback" : "restore";
  if (what === "restore") {
    if (!o.snapshotId) throw new ApiError(409, "snapshot_gone");
    const [snap] = await tx
      .select({ status: releaseSnapshots.status, databaseId: releaseSnapshots.databaseId })
      .from(releaseSnapshots)
      .where(
        and(
          eq(releaseSnapshots.id, o.snapshotId),
          eq(releaseSnapshots.appId, app.id),
          eq(releaseSnapshots.projectId, o.projectId),
        ),
      );
    if (!snap || snap.status !== "ready") throw new ApiError(409, "snapshot_gone");
    const [link] = await tx
      .select({ id: databaseLinks.id })
      .from(databaseLinks)
      .where(
        and(
          eq(databaseLinks.appId, app.id),
          eq(databaseLinks.databaseId, snap.databaseId),
          eq(databaseLinks.projectId, o.projectId),
        ),
      );
    if (!link) throw new ApiError(409, "database_not_linked");
  }
  await preflight(tx, app, what);
}

function typedName(confirm: string, app: FullApp) {
  if (confirm !== app.slug) throw new ApiError(422, "wrong_name");
}

const actionRoutes = new Hono<Env>()
  .use(`${A}/releases`, noStore)
  .use(`${A}/releases/*`, noStore)
  .use(`${A}/snapshots`, noStore)
  .use(`${A}/release-state`, noStore)
  .use("/projects/:slug/migrations", noStore)
  .get(
    `${A}/releases`,
    requireCan("project.view"),
    limit("relread", "user"),
    input("param", appParam),
    input("query", runsQuery),
    async (c) => {
      const app = await appOf(c);
      if (!app) return c.json({ error: "not_found" as const }, 404);
      const { before, limit: n } = c.req.valid("query");
      // uuidv7 ids sort by creation time, so the id is the cursor.
      const rows = await runQuery()
        .where(
          and(
            eq(releaseRuns.appId, app.id),
            eq(releaseRuns.projectId, c.get("project").id),
            before ? lt(releaseRuns.id, before) : undefined,
          ),
        )
        .orderBy(desc(releaseRuns.id))
        .limit(n + 1);
      const page = rows.slice(0, n);
      const out: ReleaseListResponse = {
        runs: page.map(presentRun),
        next: rows.length > n ? (page[page.length - 1]?.id ?? null) : null,
      };
      return c.json(out, 200);
    },
  )
  // What the page needs to decide what to show: the commands, the action running, waiting requests.
  .get(`${A}/release-state`, requireCan("project.view"), input("param", appParam), async (c) => {
    const found = await fullApp(c);
    if (!found) return c.json({ error: "not_found" as const }, 404);
    const q = db();
    const action = await activeAction(q, found.id);
    const pending = await q
      .select({ id: changeRequests.id, kind: changeRequests.kind })
      .from(changeRequests)
      .where(
        and(
          eq(changeRequests.appId, found.id),
          eq(changeRequests.status, "pending"),
          inArray(changeRequests.kind, ["release_rollback", "release_restore"]),
        ),
      );
    const linked = await linkedPostgres(found.id, c.get("project").id);
    const out: ReleaseStateView = {
      rollbackCommand: found.rollbackCommand,
      releaseCommand: found.releaseCommand,
      hasLive: await hasLiveDeployment(q, found),
      deployInProgress: await deployInProgress(q, found.id),
      action: action
        ? {
            runId: action.id,
            kind: action.kind as ReleaseRunView["kind"],
            status: action.status as ReleaseRunView["status"],
          }
        : null,
      pendingRequests: pending.map((p) => ({
        id: p.id,
        kind: p.kind as "release_rollback" | "release_restore",
      })),
      databases: linked.map((l) => l.slug),
    };
    return c.json(out, 200);
  })
  // Snapshot metadata only: never the file name, the hash or the key.
  .get(
    `${A}/snapshots`,
    requireCan("project.view"),
    limit("relread", "user"),
    input("param", appParam),
    async (c) => {
      const app = await appOf(c);
      if (!app) return c.json({ error: "not_found" as const }, 404);
      const project = c.get("project");
      const rows = await db()
        .select({
          id: releaseSnapshots.id,
          kind: releaseSnapshots.kind,
          status: releaseSnapshots.status,
          bytes: releaseSnapshots.bytes,
          pgMajor: releaseSnapshots.pgMajor,
          createdAt: releaseSnapshots.createdAt,
          releaseRunId: releaseSnapshots.releaseRunId,
          databaseId: releaseSnapshots.databaseId,
          database: databases.slug,
        })
        .from(releaseSnapshots)
        .innerJoin(databases, eq(databases.id, releaseSnapshots.databaseId))
        .where(
          and(
            eq(releaseSnapshots.appId, app.id),
            eq(releaseSnapshots.projectId, project.id),
            sql`${releaseSnapshots.status} <> 'pruned'`,
          ),
        )
        .orderBy(desc(releaseSnapshots.id))
        .limit(50);
      const ids = [...new Set(rows.map((r) => r.databaseId))];
      const links = ids.length
        ? await db()
            .select({ databaseId: databaseLinks.databaseId, app: apps.slug })
            .from(databaseLinks)
            .innerJoin(apps, eq(apps.id, databaseLinks.appId))
            .where(
              and(inArray(databaseLinks.databaseId, ids), eq(databaseLinks.projectId, project.id)),
            )
            .orderBy(asc(apps.slug))
        : [];
      const snapshots: SnapshotView[] = rows.map((r) => {
        const linkedApps = links.filter((l) => l.databaseId === r.databaseId).map((l) => l.app);
        return {
          id: r.id,
          kind: r.kind as SnapshotView["kind"],
          status: r.status as SnapshotView["status"],
          bytes: r.bytes,
          pgMajor: r.pgMajor,
          createdAt: r.createdAt,
          releaseRunId: r.releaseRunId,
          database: r.database,
          linkedApps,
          // Restorable only while the database is still linked to this app.
          restorable: r.status === "ready" && linkedApps.includes(app.slug),
        };
      });
      return c.json({ snapshots }, 200);
    },
  )
  .get(`${A}/releases/:id`, requireCan("project.view"), input("param", runParam), async (c) => {
    const app = await appOf(c);
    if (!app) return c.json({ error: "not_found" as const }, 404);
    const r = await findRun(c, app.id, c.req.valid("param").id);
    if (!r) return c.json({ error: "not_found" as const }, 404);
    return c.json({ run: presentRun(r) }, 200);
  })
  // The run's output, same visibility as a deployment's log. Lines were redacted when written.
  .get(
    `${A}/releases/:id/log`,
    requireCan("project.view"),
    limit("relread", "user"),
    input("param", runParam),
    input("query", logQuery),
    async (c) => {
      const app = await appOf(c);
      if (!app) return c.json({ error: "not_found" as const }, 404);
      const run = await findRun(c, app.id, c.req.valid("param").id);
      if (!run) return c.json({ error: "not_found" as const }, 404);
      const { after } = c.req.valid("query");
      type Line = { seq: number; ts: Date; line: string };
      let lines: Line[] = [];
      if (run.kind === "release") {
        // The release's part of the deployment's log: from_seq to to_seq, set when it started.
        const [full] = await db()
          .select({ from: releaseRuns.logFromSeq, to: releaseRuns.logToSeq })
          .from(releaseRuns)
          .where(eq(releaseRuns.id, run.id));
        if (run.deploymentId && full?.from !== null && full?.from !== undefined) {
          lines = await db()
            .select({
              seq: deploymentLogLines.seq,
              ts: deploymentLogLines.ts,
              line: deploymentLogLines.line,
            })
            .from(deploymentLogLines)
            .where(
              and(
                eq(deploymentLogLines.deploymentId, run.deploymentId),
                gt(deploymentLogLines.seq, Math.max(after, full.from - 1)),
                full.to !== null ? sql`${deploymentLogLines.seq} <= ${full.to}` : undefined,
              ),
            )
            .orderBy(asc(deploymentLogLines.seq))
            .limit(LOG_PAGE + 1);
        }
      } else {
        lines = await db()
          .select({ seq: releaseLogLines.seq, ts: releaseLogLines.ts, line: releaseLogLines.line })
          .from(releaseLogLines)
          .where(and(eq(releaseLogLines.runId, run.id), gt(releaseLogLines.seq, after)))
          .orderBy(asc(releaseLogLines.seq))
          .limit(LOG_PAGE + 1);
      }
      const more = lines.length > LOG_PAGE;
      return c.json(
        {
          lines: lines.slice(0, LOG_PAGE),
          more,
          finished: run.status !== "queued" && run.status !== "running",
        },
        200,
      );
    },
  )
  // Undo the last migration: runs the app's rollback command in a one-shot container.
  .post(
    `${A}/releases/rollback`,
    requireCan("deploy.trigger"),
    limit("build", "user"),
    limit("build-project", "project"),
    input("param", appParam),
    input("json", rollbackInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const app = await fullApp(c);
      if (!app) return c.json({ error: "not_found" as const }, 404);
      typedName(c.req.valid("json").confirmName, app);
      const direct = await can(db(), user, project.id, "deploy.approve");
      let result: ReleaseActionResponse;
      try {
        result = await db().transaction(async (tx): Promise<ReleaseActionResponse> => {
          await lockApp(tx, app.id);
          const [fresh] = await tx
            .select({
              status: apps.status,
              currentDeploymentId: apps.currentDeploymentId,
              rollbackCommand: apps.rollbackCommand,
            })
            .from(apps)
            .where(eq(apps.id, app.id));
          const cur: FullApp = { ...app, ...(fresh ?? {}) };
          await preflight(tx, cur, "rollback");
          if (!direct) {
            const r = await fileRequest(tx, {
              actorId: user.id,
              project,
              app,
              kind: "release_rollback",
              snapshotId: null,
              note: `Undo the last migration of ${app.slug} with its rollback command.`,
            });
            return { requested: true, changeId: r.changeId, created: r.created };
          }
          const [run] = await tx
            .insert(releaseRuns)
            .values({
              appId: app.id,
              projectId: project.id,
              kind: "rollback_command",
              status: "queued",
              command: cur.rollbackCommand,
              requestedBy: user.id,
            })
            .returning({ id: releaseRuns.id });
          if (!run) throw new Error("release run insert returned no row");
          const payload: ReleaseRollbackPayload = { run_id: run.id };
          await tx.insert(jobs).values({
            type: "release_rollback",
            payload,
            projectId: project.id,
            requestedBy: user.id,
          });
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "release.rollback.request",
            target: app.slug,
            metadata: { runId: run.id },
          });
          return { runId: run.id };
        });
      } catch (e) {
        if (isUniqueViolation(e)) return c.json({ error: "action_in_progress" as const }, 409);
        throw e;
      }
      return c.json(result, 202);
    },
  )
  // Restore a database to a snapshot of this app: the database goes back, newer data is lost.
  .post(
    `${A}/releases/restore`,
    requireCan("deploy.trigger"),
    limit("build", "user"),
    limit("build-project", "project"),
    input("param", appParam),
    input("json", restoreInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const app = await fullApp(c);
      if (!app) return c.json({ error: "not_found" as const }, 404);
      const body = c.req.valid("json");
      typedName(body.confirmName, app);
      const direct = await can(db(), user, project.id, "deploy.approve");
      let result: ReleaseActionResponse;
      try {
        result = await db().transaction(async (tx): Promise<ReleaseActionResponse> => {
          await lockApp(tx, app.id);
          // The snapshot must be this app's, in this project; anything else is the same 404.
          const [snap] = await tx
            .select({
              id: releaseSnapshots.id,
              status: releaseSnapshots.status,
              databaseId: releaseSnapshots.databaseId,
              database: databases.slug,
              createdAt: releaseSnapshots.createdAt,
            })
            .from(releaseSnapshots)
            .innerJoin(databases, eq(databases.id, releaseSnapshots.databaseId))
            .where(
              and(
                eq(releaseSnapshots.id, body.snapshotId),
                eq(releaseSnapshots.appId, app.id),
                eq(releaseSnapshots.projectId, project.id),
              ),
            );
          if (!snap) throw new ApiError(404, "not_found");
          if (snap.status !== "ready") throw new ApiError(409, "snapshot_gone");
          // ... of a database that is still linked to this app.
          const [link] = await tx
            .select({ id: databaseLinks.id })
            .from(databaseLinks)
            .where(
              and(
                eq(databaseLinks.appId, app.id),
                eq(databaseLinks.databaseId, snap.databaseId),
                eq(databaseLinks.projectId, project.id),
              ),
            );
          if (!link) throw new ApiError(409, "database_not_linked");
          const [freshApp] = await tx
            .select({
              status: apps.status,
              currentDeploymentId: apps.currentDeploymentId,
              rollbackCommand: apps.rollbackCommand,
            })
            .from(apps)
            .where(eq(apps.id, app.id));
          await preflight(tx, { ...app, ...(freshApp ?? {}) }, "restore");
          if (!direct) {
            const r = await fileRequest(tx, {
              actorId: user.id,
              project,
              app,
              kind: "release_restore",
              snapshotId: snap.id,
              note: `Restore the database ${snap.database} to the snapshot taken ${snap.createdAt.toISOString()}. Newer data is lost.`,
            });
            return { requested: true, changeId: r.changeId, created: r.created };
          }
          const [run] = await tx
            .insert(releaseRuns)
            .values({
              appId: app.id,
              projectId: project.id,
              kind: "restore",
              status: "queued",
              snapshotId: snap.id,
              requestedBy: user.id,
            })
            .returning({ id: releaseRuns.id });
          if (!run) throw new Error("release run insert returned no row");
          const payload: ReleaseRestorePayload = { run_id: run.id };
          await tx.insert(jobs).values({
            type: "release_restore",
            payload,
            projectId: project.id,
            requestedBy: user.id,
          });
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "release.restore.request",
            target: app.slug,
            metadata: { runId: run.id, snapshotId: snap.id, database: snap.database },
          });
          return { runId: run.id };
        });
      } catch (e) {
        if (isUniqueViolation(e)) return c.json({ error: "action_in_progress" as const }, 409);
        throw e;
      }
      return c.json(result, 202);
    },
  )
  // The project page: the latest run and the action running now, for every app.
  .get(
    "/projects/:slug/migrations",
    requireCan("project.view"),
    input("param", z.object({ slug: z.string() })),
    async (c) => {
      const project = c.get("project");
      const list = await db()
        .select({
          id: apps.id,
          slug: apps.slug,
          releaseCommand: apps.releaseCommand,
          rollbackCommand: apps.rollbackCommand,
        })
        .from(apps)
        .where(eq(apps.projectId, project.id))
        .orderBy(asc(apps.slug));
      const latest = list.length
        ? await runQuery().where(
            and(
              eq(releaseRuns.projectId, project.id),
              sql`${releaseRuns.id} = (select r2.id from release_runs r2 where r2.app_id = ${releaseRuns.appId} order by r2.id desc limit 1)`,
            ),
          )
        : [];
      const active = list.length
        ? await db()
            .select({
              appId: releaseRuns.appId,
              id: releaseRuns.id,
              kind: releaseRuns.kind,
              status: releaseRuns.status,
            })
            .from(releaseRuns)
            .where(
              and(
                eq(releaseRuns.projectId, project.id),
                sql`${releaseRuns.kind} <> 'release'`,
                inArray(releaseRuns.status, ["queued", "running"]),
              ),
            )
        : [];
      const byApp = new Map(latest.map((r) => [r.appId, presentRun(r)]));
      const out = {
        apps: list.map((a) => {
          const act = active.find((x) => x.appId === a.id);
          return {
            slug: a.slug,
            hasReleaseCommand: a.releaseCommand !== null,
            hasRollbackCommand: a.rollbackCommand !== null,
            latestRun: byApp.get(a.id) ?? null,
            action: act
              ? {
                  runId: act.id,
                  kind: act.kind as ReleaseRunView["kind"],
                  status: act.status as ReleaseRunView["status"],
                }
              : null,
          };
        }),
      };
      return c.json(out, 200);
    },
  );

export const releaseRoutes = new Hono<Env>()
  .route("/", actionRoutes)
  .use(`${BASE}`, noStore)
  .use(`${BASE}/*`, noStore)
  // Starts a read and waits for it: 200 with the answer, or 202 with a request id to poll.
  .get(
    BASE,
    requireCan("database.read"),
    limit("dbread", "user"),
    input("param", appParam),
    input("query", query),
    (c) => submit(c),
  )
  // Polls a read that was answered 202. The answer is handed over once.
  .get(
    `${BASE}/requests/:id`,
    requireCan("database.read"),
    limit("relread", "user"),
    input("param", reqParam),
    async (c) => {
      const app = await appOf(c);
      if (!app) return c.json({ error: "not_found" as const }, 404);
      const id = c.req.valid("param").id;
      const user = c.get("user");
      const project = c.get("project");
      // The request must be this user's, for a database linked to this app, of the migrations op.
      const [r] = await db()
        .select({ databaseId: dbRequests.databaseId, slug: databases.slug })
        .from(dbRequests)
        .innerJoin(databases, eq(databases.id, dbRequests.databaseId))
        .innerJoin(
          databaseLinks,
          and(eq(databaseLinks.databaseId, dbRequests.databaseId), eq(databaseLinks.appId, app.id)),
        )
        .where(
          and(
            eq(dbRequests.id, id),
            eq(dbRequests.userId, user.id),
            eq(dbRequests.projectId, project.id),
            eq(dbRequests.op, "migrations.read"),
          ),
        );
      if (!r) return c.json({ error: "not_found" as const }, 404);
      return respond(c, id, r.slug, await take(id, user.id, r.databaseId, project.id));
    },
  )
  // Every error from this group is a fixed code: no message, stack or SQL.
  .onError((err, c) => {
    c.header("Cache-Control", "no-store");
    if (err instanceof ApiError) return c.json({ error: err.code, ...err.extra }, err.status);
    if (err instanceof HTTPException) return c.json({ error: "bad_request" as const }, 400);
    console.error("releases: internal error", err instanceof Error ? err.name : "unknown");
    return c.json({ error: "internal" as const }, 500);
  });
