import { and, asc, count, eq, inArray, sql, sum } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import {
  type DatabaseDeletePayload,
  DatabaseDiskBudgetMB,
  DatabaseMemoryBudgetMB,
  type DatabasePayload,
  MaxDatabasesPerProject,
  MaxDatabasesPlatform,
} from "../../shared/contracts";
import { audit } from "../audit";
import { databaseFamilies } from "../config";
import {
  apps,
  databaseLinks,
  databases,
  db,
  deployments,
  jobs,
  projectBackupTargets,
  projects,
  type Tx,
} from "../db";
import { gatedDeploy } from "../deploy-gate";
import { input } from "../http";
import { refuseManagedLink } from "../managed";
import { type Env, requireCan } from "../middleware";
import { allowed, MIN_ROLE } from "../permissions";
import { ApiError, slugSchema } from "../rules";

// Managed databases: the lifecycle API. Every handler starts
// with requireCan(), scopes the database to the project (another project's
// database is 404), selects explicit columns (never sealed_* or key_id) and
// writes its audit row in the same transaction. The panel only inserts rows:
// the agent does everything else.

// Same shape as the databases.slug CHECK: starts with a letter, 30 chars at most,
// no "--", never the reserved prefix "modulo-".
export const databaseSlug = z
  .string()
  .min(1)
  .max(30)
  .regex(/^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$/)
  .refine((s) => !s.includes("--") && !s.startsWith("modulo-"), "That name is reserved");

// Variable name of a link: same rule as env vars (PORT, HOSTNAME and MODULO_* are reserved).
export const linkEnvKey = z
  .string()
  .max(128)
  .regex(/^[A-Za-z_][A-Za-z0-9_]*$/)
  .refine(
    (k) => !["PORT", "HOSTNAME"].includes(k) && !k.startsWith("MODULO_"),
    "That name is reserved",
  );

// databases.error while a password rotation is sealed in the row but not yet
// applied (agent/internal/dbmgr/rotate.go RotationMarker; a contract test keeps
// the two in step). The panel must never clear it, and never show it as an error.
export const ROTATION_MARKER =
  "Password rotation is pending: the new password is saved but not yet applied. It is being retried.";
// Clears `error` for a restart or retry, except the rotation marker.
const keepMarker = sql`case when ${databases.error} = ${ROTATION_MARKER} then ${databases.error} else null end`;

const projectParam = z.object({ slug: z.string() });
const dbParam = projectParam.extend({ db: databaseSlug });
const linkParam = dbParam.extend({ app: slugSchema });

const createInput = z.object({
  name: databaseSlug,
  kind: z.enum(["postgres", "redis"]),
  version: z.string().regex(/^[0-9]{1,2}$/),
  links: z
    .array(z.object({ app: slugSchema, envKey: linkEnvKey.optional() }))
    .max(8)
    .optional(),
});
// `finalBackup: "skip"` deletes without the final backup. It needs the second
// typed word and backup.manage, and is audited. It is ignored when no final backup
// would be taken anyway.
const deleteInput = z.object({
  confirm: z.string().min(1).max(64),
  finalBackup: z.enum(["require", "skip"]).optional(),
  confirmSkip: z.string().max(32).optional(),
});
export const SKIP_WORD = "no backup";
const linkInput = z.object({ envKey: linkEnvKey.optional() });

const tooBig = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// Offered majors (default first) and the limits a new database gets. They
// mirror contracts/databases.go; tests/databases-contract.test.ts fails on drift.
export const KINDS = {
  postgres: { versions: ["18", "17"], memoryMb: 512, cpuMillis: 1000, diskQuotaMb: 2048 },
  redis: { versions: ["7", "8"], memoryMb: 128, cpuMillis: 500, diskQuotaMb: 512 },
} as const;
type Kind = keyof typeof KINDS;

// Explicit columns. Never the sealed_* columns, key_id, image_ref, or the
// container and volume names (internal). Passwords and URLs exist only in the agent.
const columns = {
  id: databases.id,
  slug: databases.slug,
  kind: databases.kind,
  version: databases.version,
  status: databases.status,
  sourceAppId: databases.sourceAppId,
  health: databases.health,
  healthAt: databases.healthAt,
  error: databases.error,
  deleteBlockedCode: databases.deleteBlockedCode,
  memoryMb: databases.memoryMb,
  cpuMillis: databases.cpuMillis,
  diskQuotaMb: databases.diskQuotaMb,
  volumeBytes: databases.volumeBytes,
  volumeAt: databases.volumeAt,
  overQuota: databases.overQuota,
  readOnlyGuard: databases.readOnlyGuard,
  createdVia: databases.createdVia,
  createdAt: databases.createdAt,
};

type Row = {
  id: string;
  slug: string;
  sourceAppId: string | null;
  kind: string;
  version: string;
  status: string;
  health: string | null;
  healthAt: Date | null;
  error: string | null;
  deleteBlockedCode: string | null;
  memoryMb: number;
  cpuMillis: number;
  diskQuotaMb: number;
  volumeBytes: number | null;
  volumeAt: Date | null;
  overQuota: boolean;
  readOnlyGuard: boolean;
  createdVia: string;
  createdAt: Date;
};

type LinkRow = {
  databaseId: string;
  appSlug: string;
  appName: string;
  envKey: string;
  updatedAt: Date;
  since: Date | null; // when the app's live deployment started
};

const presentLink = (l: LinkRow) => ({
  app: l.appSlug,
  appName: l.appName,
  envKey: l.envKey,
  updatedAt: l.updatedAt,
  needsRedeploy: !!l.since && l.updatedAt > l.since,
});

type Q = Tx | ReturnType<typeof db>;

type FinalFlags = { postgres: boolean; redis: boolean };

// Would a delete of a database of this project take a final backup? The agent
// decides again from the same rule (FinalApplies), so this only tells the user.
async function finalFlags(q: Q, projectId: string): Promise<FinalFlags> {
  const [t] = await q
    .select({
      enabled: projectBackupTargets.enabled,
      testOk: projectBackupTargets.testOk,
      includeRedis: projectBackupTargets.includeRedis,
    })
    .from(projectBackupTargets)
    .where(eq(projectBackupTargets.projectId, projectId));
  const usable = !!t && t.enabled && t.testOk === true;
  return { postgres: usable, redis: usable && !!t?.includeRedis };
}

// The shape the database pages read: `name` is the slug, `quotaMb` the disk quota,
// `sourceApp` the slug of the app whose modulo.yml created it.
function present(r: Row, links: LinkRow[], sourceApp: string | null, finals: FinalFlags) {
  const { sourceAppId: _s, ...rest } = r;
  const rotating = r.error === ROTATION_MARKER;
  return {
    ...rest,
    // The marker is bookkeeping, never an error message.
    error: rotating ? null : r.error,
    rotationPending: rotating,
    // Deleting this database first takes a final backup (the project has an
    // enabled, tested target; Redis only with include_redis). The dialog says so.
    finalBackup: r.kind === "redis" ? finals.redis : finals.postgres,
    name: r.slug,
    quotaMb: r.diskQuotaMb,
    sourceApp,
    links: links.filter((l) => l.databaseId === r.id).map(presentLink),
  };
}

async function sourceApps(q: Q, rows: Row[]) {
  const ids = rows.map((r) => r.sourceAppId).filter((x): x is string => !!x);
  if (ids.length === 0) return new Map<string, string>();
  const found = await q
    .select({ id: apps.id, slug: apps.slug })
    .from(apps)
    .where(inArray(apps.id, ids));
  return new Map(found.map((a) => [a.id, a.slug]));
}

// Links with the start time of each app's live deployment, for needsRedeploy.
async function linksFor(q: Q, projectId: string, databaseIds: string[]): Promise<LinkRow[]> {
  if (databaseIds.length === 0) return [];
  const rows = await q
    .select({
      databaseId: databaseLinks.databaseId,
      appSlug: apps.slug,
      appName: apps.name,
      envKey: databaseLinks.envKey,
      updatedAt: databaseLinks.updatedAt,
      startedAt: deployments.startedAt,
      createdAt: deployments.createdAt,
      depStatus: deployments.status,
    })
    .from(databaseLinks)
    .innerJoin(apps, eq(apps.id, databaseLinks.appId))
    .leftJoin(deployments, eq(deployments.id, apps.currentDeploymentId))
    .where(
      and(eq(databaseLinks.projectId, projectId), inArray(databaseLinks.databaseId, databaseIds)),
    )
    .orderBy(asc(apps.slug), asc(databaseLinks.envKey));
  return rows.map((r) => ({
    databaseId: r.databaseId,
    appSlug: r.appSlug,
    appName: r.appName,
    envKey: r.envKey,
    updatedAt: r.updatedAt,
    since: r.depStatus === "live" ? (r.startedAt ?? r.createdAt) : null,
  }));
}

async function presentOne(q: Q, projectId: string, slug: string) {
  const [row] = await q
    .select(columns)
    .from(databases)
    .where(and(eq(databases.projectId, projectId), eq(databases.slug, slug)));
  if (!row) throw new ApiError(404, "not_found");
  const src = await sourceApps(q, [row]);
  return present(
    row,
    await linksFor(q, projectId, [row.id]),
    row.sourceAppId ? (src.get(row.sourceAppId) ?? null) : null,
    await finalFlags(q, projectId),
  );
}

// Locks the row so two clicks cannot both change its status.
async function lockDatabase(tx: Tx, projectId: string, slug: string) {
  const [row] = await tx
    .select({
      id: databases.id,
      slug: databases.slug,
      kind: databases.kind,
      status: databases.status,
      hasSecrets: sql<boolean>`${databases.sealedPassword} is not null`,
    })
    .from(databases)
    .where(and(eq(databases.projectId, projectId), eq(databases.slug, slug)))
    .for("update");
  if (!row) throw new ApiError(404, "not_found");
  return row;
}

async function queue(
  tx: Tx,
  type: "database_create" | "database_restart" | "database_delete" | "database_rotate_password",
  projectId: string,
  userId: string,
  databaseId: string,
) {
  const payload: DatabasePayload = { database_id: databaseId };
  await tx.insert(jobs).values({ type, payload, projectId, requestedBy: userId });
}

// Postgres error code, constraint and message, whether or not drizzle wrapped it.
function pgError(err: unknown): { code?: string; constraint?: string; message: string } {
  const e = err as {
    code?: string;
    constraint_name?: string;
    message?: string;
    cause?: { code?: string; constraint_name?: string; message?: string };
  };
  const inner = e?.cause?.code ? e.cause : e;
  return { code: inner?.code, constraint: inner?.constraint_name, message: inner?.message ?? "" };
}

// Fixed plain-language text for each refusal, sent as `message` next to the code.
const MESSAGES: Record<string, string> = {
  project_limit: "This project already has the most databases it can have (4).",
  platform_limit: "The server already runs the most databases it can (12).",
  disk_budget: "The server has no disk budget left for another database.",
  memory_budget: "The server has no memory budget left for another database.",
  name_in_use: "A database with that name already exists in this project.",
  already_linked: "That app is already linked to this database.",
  env_key_in_use: "That variable name is already used by an env var or another link of this app.",
};
const conflict = (code: string) => new ApiError(409, code, { message: MESSAGES[code] });

// Database refusals become fixed codes (the limit and collision triggers of
// migration 00005). Nothing from the error text is echoed.
function refusal(err: unknown): ApiError | null {
  const { code, constraint, message } = pgError(err);
  if (code === "23514") {
    if (message.includes("limit per project")) return conflict("project_limit");
    if (message.includes("limit on this platform")) return conflict("platform_limit");
    if (message.includes("disk budget")) return conflict("disk_budget");
    if (message.includes("memory budget")) return conflict("memory_budget");
    return null;
  }
  if (code === "23505") {
    if (constraint === "databases_project_slug_uk") return conflict("name_in_use");
    if (constraint === "database_links_app_db_uk") return conflict("already_linked");
    if (
      constraint === "database_links_app_key_uk" ||
      message.includes("env var named") ||
      message.includes("set by a linked database")
    ) {
      return conflict("env_key_in_use");
    }
    return null;
  }
  // The project went away while this ran (a project delete won the race).
  if (code === "23503") return new ApiError(404, "not_found");
  return null;
}

// First Postgres linked to an app is DATABASE_URL, first Redis REDIS_URL; any
// further link is <NAME>_URL.
async function defaultEnvKey(tx: Tx, appId: string, kind: string, slug: string) {
  const [n] = await tx
    .select({ n: count() })
    .from(databaseLinks)
    .innerJoin(databases, eq(databases.id, databaseLinks.databaseId))
    .where(and(eq(databaseLinks.appId, appId), eq(databases.kind, kind)));
  if ((n?.n ?? 0) === 0) return kind === "redis" ? "REDIS_URL" : "DATABASE_URL";
  return `${slug.toUpperCase().replace(/-/g, "_")}_URL`;
}

async function appInProject(tx: Tx, projectId: string, slug: string) {
  const [a] = await tx
    .select({
      id: apps.id,
      slug: apps.slug,
      status: apps.status,
      configSourceId: apps.configSourceId,
      managedFields: apps.managedFields,
    })
    .from(apps)
    .where(and(eq(apps.projectId, projectId), eq(apps.slug, slug)))
    .for("share");
  if (!a) throw new ApiError(404, "not_found");
  if (a.status !== "active") throw new ApiError(409, "app_deleting");
  return a;
}

async function budget(projectId: string) {
  const [p] = await db()
    .select({ n: count() })
    .from(databases)
    .where(eq(databases.projectId, projectId));
  const [all] = await db()
    .select({
      n: count(),
      disk: sum(databases.diskQuotaMb).mapWith(Number),
      mem: sum(databases.memoryMb).mapWith(Number),
    })
    .from(databases);
  return {
    used: p?.n ?? 0,
    limit: MaxDatabasesPerProject,
    platform: {
      used: all?.n ?? 0,
      limit: MaxDatabasesPlatform,
      diskQuotaMbUsed: all?.disk ?? 0,
      diskQuotaMbLimit: DatabaseDiskBudgetMB,
      memoryMbUsed: all?.mem ?? 0,
      memoryMbLimit: DatabaseMemoryBudgetMB,
    },
  };
}

export const databaseRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/databases",
    requireCan("project.view"),
    input("param", projectParam),
    async (c) => {
      const project = c.get("project");
      const rows = await db()
        .select(columns)
        .from(databases)
        .where(eq(databases.projectId, project.id))
        .orderBy(asc(databases.createdAt));
      const links = await linksFor(
        db(),
        project.id,
        rows.map((r) => r.id),
      );
      const src = await sourceApps(db(), rows);
      const finals = await finalFlags(db(), project.id);
      return c.json({
        databases: rows.map((r) =>
          present(r, links, r.sourceAppId ? (src.get(r.sourceAppId) ?? null) : null, finals),
        ),
        budget: await budget(project.id),
      });
    },
  )
  .get(
    "/projects/:slug/databases/options",
    requireCan("project.view"),
    input("param", projectParam),
    async (c) => {
      return c.json({
        versions: { postgres: [...KINDS.postgres.versions], redis: [...KINDS.redis.versions] },
        kinds: KINDS,
        limits: {
          perProject: MaxDatabasesPerProject,
          platform: MaxDatabasesPlatform,
          diskBudgetMb: DatabaseDiskBudgetMB,
          memoryBudgetMb: DatabaseMemoryBudgetMB,
        },
        budget: await budget(c.get("project").id),
      });
    },
  )
  .post(
    "/projects/:slug/databases",
    requireCan("database.add"),
    tooBig,
    input("param", projectParam),
    input("json", createInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");
      const kind: Kind = body.kind;
      const defaults = KINDS[kind];
      if (!(defaults.versions as readonly string[]).includes(body.version)) {
        throw new ApiError(400, "invalid_version", { offered: defaults.versions });
      }
      const wanted = body.links ?? [];
      if (new Set(wanted.map((l) => l.app)).size !== wanted.length) {
        throw new ApiError(400, "duplicate_app");
      }
      try {
        const created = await db().transaction(async (tx) => {
          // A project delete locks this row FOR UPDATE; sharing it here makes
          // the two serialise (a create that loses finds the project gone).
          const [p] = await tx
            .select({ id: projects.id })
            .from(projects)
            .where(eq(projects.id, project.id))
            .for("share");
          if (!p) throw new ApiError(404, "not_found");
          // The next insert takes the configured name and role families (default Modulo).
          const fam = databaseFamilies();
          await tx.execute(
            sql`select set_config('modulo.db_name_prefix', ${fam.name}, true), set_config('modulo.db_role_prefix', ${fam.role}, true)`,
          );
          const [row] = await tx
            .insert(databases)
            .values({
              projectId: project.id,
              slug: body.name,
              kind,
              version: body.version,
              memoryMb: defaults.memoryMb,
              cpuMillis: defaults.cpuMillis,
              diskQuotaMb: defaults.diskQuotaMb,
              createdBy: user.id,
            })
            .returning({ id: databases.id });
          if (!row) throw new Error("database insert returned no row");
          for (const l of wanted) {
            const a = await appInProject(tx, project.id, l.app);
            refuseManagedLink(a, null);
            const envKey = l.envKey ?? (await defaultEnvKey(tx, a.id, kind, body.name));
            await tx.insert(databaseLinks).values({
              databaseId: row.id,
              appId: a.id,
              projectId: project.id,
              envKey,
              createdBy: user.id,
            });
          }
          await queue(tx, "database_create", project.id, user.id, row.id);
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "database.created",
            target: body.name,
            metadata: { kind, version: body.version, links: wanted.map((l) => l.app) },
          });
          return presentOne(tx, project.id, body.name);
        });
        return c.json(created, 201);
      } catch (err) {
        throw refusal(err) ?? err;
      }
    },
  )
  .post(
    "/projects/:slug/databases/:db/retry",
    requireCan("database.add"),
    input("param", dbParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").db;
      const result = await db().transaction(async (tx) => {
        const row = await lockDatabase(tx, project.id, slug);
        if (row.status !== "error") throw new ApiError(409, "not_in_error");
        await tx
          .update(databases)
          .set({ status: "creating", error: keepMarker, updatedAt: new Date() })
          .where(eq(databases.id, row.id));
        await queue(tx, "database_create", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.retried",
          target: row.slug,
        });
        return presentOne(tx, project.id, slug);
      });
      return c.json(result);
    },
  )
  .post(
    "/projects/:slug/databases/:db/restart",
    requireCan("database.restart"),
    input("param", dbParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").db;
      const result = await db().transaction(async (tx) => {
        const row = await lockDatabase(tx, project.id, slug);
        if (row.status === "deleting") throw new ApiError(409, "deleting");
        // 'restarting' needs the sealed passwords (a CHECK); a database that
        // failed before sealing has to be retried, not restarted.
        if (!["ready", "error"].includes(row.status) || !row.hasSecrets) {
          throw new ApiError(409, "not_restartable");
        }
        await tx
          .update(databases)
          .set({ status: "restarting", error: keepMarker, updatedAt: new Date() })
          .where(eq(databases.id, row.id));
        await queue(tx, "database_restart", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.restarted",
          target: row.slug,
        });
        return presentOne(tx, project.id, slug);
      });
      return c.json(result);
    },
  )
  // Rotation: the agent generates and seals the new password; this route takes
  // and returns none. Status stays 'ready' (the agent reports its own progress).
  .post(
    "/projects/:slug/databases/:db/rotate-password",
    requireCan("database.rotate"),
    input("param", dbParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").db;
      const result = await db().transaction(async (tx) => {
        const row = await lockDatabase(tx, project.id, slug);
        if (row.status !== "ready") throw new ApiError(409, "not_ready");
        const [open] = await tx
          .select({ id: jobs.id })
          .from(jobs)
          .where(
            and(
              eq(jobs.type, "database_rotate_password"),
              sql`${jobs.payload}->>'database_id' = ${row.id}`,
              inArray(jobs.status, ["queued", "running"]),
            ),
          )
          .limit(1);
        if (open) throw new ApiError(409, "rotation_in_progress");
        const linked = await linksFor(tx, project.id, [row.id]);
        const appSlugs = [...new Set(linked.map((l) => l.appSlug))];
        await queue(tx, "database_rotate_password", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.password_rotated",
          target: row.slug,
          metadata: { apps: appSlugs },
        });
        return { queued: true as const, apps: appSlugs };
      });
      return c.json(result, 202);
    },
  )
  .delete(
    "/projects/:slug/databases/:db",
    requireCan("database.delete"),
    tooBig,
    input("param", dbParam),
    input("json", deleteInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { db: slug } = c.req.valid("param");
      const { confirm, finalBackup, confirmSkip } = c.req.valid("json");
      const mode = await db().transaction(async (tx) => {
        // Not found comes before the confirmation check, so a typed name can
        // never be used to probe for a database.
        const row = await lockDatabase(tx, project.id, slug);
        if (confirm !== slug) throw new ApiError(400, "slug_mismatch");
        const flags = await finalFlags(tx, project.id);
        const needsFinal = row.kind === "redis" ? flags.redis : flags.postgres;
        let mode: "required" | "skipped" | "none" = needsFinal ? "required" : "none";
        if (needsFinal && finalBackup === "skip") {
          if (!allowed(c.get("role"), user.isPlatformAdmin, "backup.manage")) {
            throw new ApiError(403, "forbidden");
          }
          if (confirmSkip !== SKIP_WORD) throw new ApiError(400, "skip_mismatch");
          mode = "skipped";
        }
        // Already deleting: queue again (the agent's handler is idempotent), so
        // a delete whose job failed can be retried.
        await tx
          .update(databases)
          .set({ status: "deleting", deleteBlockedCode: null, updatedAt: new Date() })
          .where(eq(databases.id, row.id));
        const payload: DatabaseDeletePayload = {
          database_id: row.id,
          ...(mode === "skipped" ? { final_backup: "skip" } : {}),
        };
        await tx.insert(jobs).values({
          type: "database_delete",
          payload,
          projectId: project.id,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.deleted",
          target: row.slug,
          metadata: { kind: row.kind, final_backup: mode },
        });
        return mode;
      });
      return c.json({ ok: true as const, finalBackup: mode }, 202);
    },
  )
  .put(
    "/projects/:slug/databases/:db/links/:app",
    requireCan("database.link"),
    tooBig,
    input("param", linkParam),
    input("json", linkInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { db: dbSlug, app: appSlug } = c.req.valid("param");
      const { envKey } = c.req.valid("json");
      try {
        const link = await db().transaction(async (tx) => {
          const row = await lockDatabase(tx, project.id, dbSlug);
          if (row.status === "deleting") throw new ApiError(409, "deleting");
          const a = await appInProject(tx, project.id, appSlug);
          const [existing] = await tx
            .select({
              id: databaseLinks.id,
              envKey: databaseLinks.envKey,
              configSourceId: databaseLinks.configSourceId,
            })
            .from(databaseLinks)
            .where(and(eq(databaseLinks.appId, a.id), eq(databaseLinks.databaseId, row.id)))
            .for("update");
          // A modulo.yml that owns the app's databases (or made this link) decides them.
          refuseManagedLink(a, existing ?? null);
          const key =
            envKey ?? existing?.envKey ?? (await defaultEnvKey(tx, a.id, row.kind, dbSlug));
          if (existing) {
            await tx
              .update(databaseLinks)
              .set({ envKey: key, updatedAt: new Date() })
              .where(eq(databaseLinks.id, existing.id));
          } else {
            await tx.insert(databaseLinks).values({
              databaseId: row.id,
              appId: a.id,
              projectId: project.id,
              envKey: key,
              createdBy: user.id,
            });
          }
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "database.linked",
            target: row.slug,
            metadata: { app: a.slug, envKey: key },
          });
          const links = await linksFor(tx, project.id, [row.id]);
          return links.find((l) => l.appSlug === a.slug);
        });
        if (!link) throw new Error("link vanished");
        return c.json(presentLink(link));
      } catch (err) {
        throw refusal(err) ?? err;
      }
    },
  )
  .delete(
    "/projects/:slug/databases/:db/links/:app",
    requireCan("database.link"),
    input("param", linkParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { db: dbSlug, app: appSlug } = c.req.valid("param");
      await db().transaction(async (tx) => {
        const row = await lockDatabase(tx, project.id, dbSlug);
        const [a] = await tx
          .select({
            id: apps.id,
            configSourceId: apps.configSourceId,
            managedFields: apps.managedFields,
          })
          .from(apps)
          .where(and(eq(apps.projectId, project.id), eq(apps.slug, appSlug)));
        if (!a) throw new ApiError(404, "not_found");
        const [link] = await tx
          .select({ configSourceId: databaseLinks.configSourceId })
          .from(databaseLinks)
          .where(and(eq(databaseLinks.appId, a.id), eq(databaseLinks.databaseId, row.id)))
          .for("update");
        if (!link) throw new ApiError(404, "not_found");
        refuseManagedLink(a, link);
        const gone = await tx
          .delete(databaseLinks)
          .where(and(eq(databaseLinks.appId, a.id), eq(databaseLinks.databaseId, row.id)))
          .returning({ envKey: databaseLinks.envKey });
        if (gone.length === 0) throw new ApiError(404, "not_found");
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.unlinked",
          target: row.slug,
          metadata: { app: appSlug, envKey: gone[0]?.envKey },
        });
      });
      return c.json({ ok: true as const });
    },
  )
  // Needs deploy.trigger as well as database.link.
  .post(
    "/projects/:slug/databases/:db/redeploy-linked",
    requireCan("database.link"),
    input("param", dbParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      if (!allowed(c.get("role"), user.isPlatformAdmin, "deploy.trigger")) {
        return c.json({ error: "forbidden" as const, needs: MIN_ROLE["deploy.trigger"] }, 403);
      }
      const dbSlug = c.req.valid("param").db;
      const result = await db().transaction(async (tx) => {
        const row = await lockDatabase(tx, project.id, dbSlug);
        const linked = await tx
          .select({
            id: apps.id,
            slug: apps.slug,
            status: apps.status,
            currentDeploymentId: apps.currentDeploymentId,
          })
          .from(databaseLinks)
          .innerJoin(apps, eq(apps.id, databaseLinks.appId))
          .where(eq(databaseLinks.databaseId, row.id))
          .orderBy(asc(apps.slug));
        const queued: string[] = [];
        const requested: { app: string; changeId: string }[] = [];
        const skipped: { app: string; reason: string }[] = [];
        for (const a of linked) {
          if (a.status !== "active") {
            skipped.push({ app: a.slug, reason: "app_deleting" });
            continue;
          }
          if (!a.currentDeploymentId) {
            skipped.push({ app: a.slug, reason: "no_live_deployment" });
            continue;
          }
          const [busy] = await tx
            .select({ id: deployments.id })
            .from(deployments)
            .where(
              and(
                eq(deployments.appId, a.id),
                inArray(deployments.status, ["queued", "deploying"]),
              ),
            )
            .limit(1);
          if (busy) {
            skipped.push({ app: a.slug, reason: "in_progress" });
            continue;
          }
          const [cur] = await tx
            .select()
            .from(deployments)
            .where(and(eq(deployments.id, a.currentDeploymentId), eq(deployments.status, "live")));
          if (!cur) {
            skipped.push({ app: a.slug, reason: "no_live_deployment" });
            continue;
          }
          // Without deploy.approve this only files a request for each app.
          const r = await gatedDeploy(tx, {
            actor: user,
            project,
            app: a,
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
          if (r.mode === "requested") {
            requested.push({ app: a.slug, changeId: r.changeId });
            continue;
          }
          const id = r.id;
          queued.push(a.slug);
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "deploy.redeploy",
            target: a.slug,
            metadata: { deploymentId: id, viaDatabase: row.slug },
          });
        }
        return { queued, requested, skipped };
      });
      return c.json(result, 202);
    },
  );
