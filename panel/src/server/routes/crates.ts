import { and, asc, count, eq, inArray, sql, sum } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import {
  CrateDefaultEnvPrefix,
  CrateEnvAccessKeyID,
  CrateEnvBucket,
  CrateEnvEndpoint,
  CrateEnvForcePathStyle,
  CrateEnvPrefixPattern,
  CrateEnvRegion,
  CrateEnvSecretKey,
  CrateHostLabel,
  type CrateLinkPayload,
  type CratePayload,
  CratePlatformBudgetMB,
  CrateQuotaDefaultMB,
  CrateQuotaMaxMB,
  CrateQuotaMinMB,
  CrateRegion,
  MaxCrateLinksPerProject,
  MaxCratesPerProject,
  MaxCratesPlatform,
} from "../../shared/contracts";
import { audit } from "../audit";
import { instance } from "../config";
import { apps, bucketLinks, buckets, db, deployments, jobs, projects, type Tx } from "../db";
import { gatedDeploy } from "../deploy-gate";
import { input } from "../http";
import { refuseManagedCrateLink } from "../managed";
import { type Env, requireCan } from "../middleware";
import { allowed, MIN_ROLE } from "../permissions";
import { ApiError, slugSchema } from "../rules";

// Crates (project storage on Garage): the lifecycle API. Same shape
// as databases.ts. Every handler starts with requireCan(), scopes the crate to the
// project (another project's crate is 404), selects explicit columns (never sealed_*,
// key_id or garage_key_id) and writes its audit row in the same transaction. The
// panel only inserts rows: the agent makes the Garage bucket and every key, seals the
// secrets, and no response here carries a key, a secret or a presigned URL.

// Same shape as the buckets.slug CHECK (contracts.CrateSlugPattern): starts with a
// letter, 30 chars at most, no "--", never the reserved prefix "modulo-".
export const crateSlug = z
  .string()
  .min(1)
  .max(30)
  .regex(/^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$/)
  .refine((s) => !s.includes("--") && !s.startsWith("modulo-"), "That name is reserved");

// Same as bucket_links.env_prefix (CrateEnvPrefixPattern) and its reserved prefixes.
export const envPrefix = z
  .string()
  .regex(new RegExp(CrateEnvPrefixPattern))
  .refine((p) => !p.startsWith("MODULO_"), "That prefix is reserved");

const projectParam = z.object({ slug: z.string() });
const crateParam = projectParam.extend({ crate: crateSlug });
const linkParam = crateParam.extend({ app: slugSchema });

const createInput = z.object({
  name: crateSlug,
  quotaMb: z.number().int().min(CrateQuotaMinMB).max(CrateQuotaMaxMB).optional(),
});
const quotaInput = z.object({
  quotaMb: z.number().int().min(CrateQuotaMinMB).max(CrateQuotaMaxMB),
});
const deleteInput = z.object({ confirm: z.string().min(1).max(64) });
const linkInput = z.object({ envPrefix: envPrefix.optional() });

const tooBig = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// The six variable names a link with this prefix creates (contracts.CrateEnvNames in Go).
const CrateEnvNames = (prefix: string) =>
  [
    CrateEnvEndpoint,
    CrateEnvRegion,
    CrateEnvBucket,
    CrateEnvAccessKeyID,
    CrateEnvSecretKey,
    CrateEnvForcePathStyle,
  ].map((s) => prefix + s);

type Q = Tx | ReturnType<typeof db>;

// Explicit columns. Never sealed_browse_secret, key_id or garage_key_id: they are the
// agent's, and the panel's answers carry names, status, sizes and times only.
const columns = {
  id: buckets.id,
  slug: buckets.slug,
  status: buckets.status,
  error: buckets.error,
  s3Name: buckets.s3Name,
  quotaMb: buckets.quotaMb,
  maxObjects: buckets.maxObjects,
  bytesUsed: buckets.bytesUsed,
  objectsUsed: buckets.objectsUsed,
  unfinishedBytes: buckets.unfinishedBytes,
  usageAt: buckets.usageAt,
  overQuota: buckets.overQuota,
  sourceAppId: buckets.sourceAppId,
  createdVia: buckets.createdVia,
  createdAt: buckets.createdAt,
};

type Row = {
  id: string;
  slug: string;
  status: string;
  error: string | null;
  s3Name: string | null;
  quotaMb: number;
  maxObjects: number | null;
  bytesUsed: number | null;
  objectsUsed: number | null;
  unfinishedBytes: number | null;
  usageAt: Date | null;
  overQuota: boolean;
  sourceAppId: string | null;
  createdVia: string;
  createdAt: Date;
};

type LinkRow = {
  bucketId: string;
  appSlug: string;
  appName: string;
  envPrefix: string;
  status: string;
  retiring: boolean;
  rotatedAt: Date | null;
  updatedAt: Date;
  since: Date | null; // when the app's live deployment started
};

const presentLink = (l: LinkRow) => ({
  app: l.appSlug,
  appName: l.appName,
  envPrefix: l.envPrefix,
  // The six variable NAMES the app gets (values are filled in by the agent at deploy time).
  envNames: CrateEnvNames(l.envPrefix),
  status: l.status,
  rotating: l.retiring,
  rotatedAt: l.rotatedAt,
  updatedAt: l.updatedAt,
  needsRedeploy: l.status !== "pending" && !!l.since && l.updatedAt > l.since,
});

// The non-secret values of "use it from code". Never a key: keys exist only as sealed
// boxes in the database and reach an app through a link at deploy time.
function connectInfo(r: Row) {
  return {
    endpoint: `https://${CrateHostLabel}.${instance().appDomain}`,
    region: CrateRegion,
    bucket: r.s3Name,
    forcePathStyle: true as const,
    defaultPrefix: CrateDefaultEnvPrefix,
  };
}

function present(r: Row, links: LinkRow[], sourceApp: string | null) {
  const { sourceAppId: _s, ...rest } = r;
  return {
    ...rest,
    name: r.slug,
    sourceApp,
    links: links.filter((l) => l.bucketId === r.id).map(presentLink),
    connect: connectInfo(r),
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

async function linksFor(q: Q, projectId: string, bucketIds: string[]): Promise<LinkRow[]> {
  if (bucketIds.length === 0) return [];
  const rows = await q
    .select({
      bucketId: bucketLinks.bucketId,
      appSlug: apps.slug,
      appName: apps.name,
      envPrefix: bucketLinks.envPrefix,
      status: bucketLinks.status,
      retiring: sql<boolean>`${bucketLinks.retiringKeyId} is not null`,
      rotatedAt: bucketLinks.rotatedAt,
      updatedAt: bucketLinks.updatedAt,
      startedAt: deployments.startedAt,
      createdAt: deployments.createdAt,
      depStatus: deployments.status,
    })
    .from(bucketLinks)
    .innerJoin(apps, eq(apps.id, bucketLinks.appId))
    .leftJoin(deployments, eq(deployments.id, apps.currentDeploymentId))
    .where(and(eq(bucketLinks.projectId, projectId), inArray(bucketLinks.bucketId, bucketIds)))
    .orderBy(asc(apps.slug), asc(bucketLinks.envPrefix));
  return rows.map((r) => ({
    bucketId: r.bucketId,
    appSlug: r.appSlug,
    appName: r.appName,
    envPrefix: r.envPrefix,
    status: r.status,
    retiring: r.retiring,
    rotatedAt: r.rotatedAt,
    updatedAt: r.updatedAt,
    since: r.depStatus === "live" ? (r.startedAt ?? r.createdAt) : null,
  }));
}

async function presentOne(q: Q, projectId: string, slug: string) {
  const [row] = await q
    .select(columns)
    .from(buckets)
    .where(and(eq(buckets.projectId, projectId), eq(buckets.slug, slug)));
  if (!row) throw new ApiError(404, "not_found");
  const src = await sourceApps(q, [row]);
  return present(
    row,
    await linksFor(q, projectId, [row.id]),
    row.sourceAppId ? (src.get(row.sourceAppId) ?? null) : null,
  );
}

// Locks the row so two clicks cannot both change its status.
async function lockCrate(tx: Tx, projectId: string, slug: string) {
  const [row] = await tx
    .select({
      id: buckets.id,
      slug: buckets.slug,
      status: buckets.status,
      quotaMb: buckets.quotaMb,
      bytesUsed: buckets.bytesUsed,
    })
    .from(buckets)
    .where(and(eq(buckets.projectId, projectId), eq(buckets.slug, slug)))
    .for("update");
  if (!row) throw new ApiError(404, "not_found");
  return row;
}

async function queueCrate(
  tx: Tx,
  type: "crate_create" | "crate_delete",
  projectId: string,
  userId: string,
  crateId: string,
) {
  const payload: CratePayload = { crate_id: crateId };
  await tx.insert(jobs).values({ type, payload, projectId, requestedBy: userId });
}

async function queueLink(
  tx: Tx,
  type: "crate_link" | "crate_unlink" | "crate_rotate",
  projectId: string,
  userId: string,
  linkId: string,
) {
  const payload: CrateLinkPayload = { link_id: linkId };
  await tx.insert(jobs).values({ type, payload, projectId, requestedBy: userId });
}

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
  project_limit: `This project already has the most crates it can have (${MaxCratesPerProject}).`,
  platform_limit: `The server already holds the most crates it can (${MaxCratesPlatform}).`,
  storage_budget: "The server has no storage budget left for that much space.",
  link_limit: `This project already has the most crate links it can have (${MaxCrateLinksPerProject}).`,
  name_in_use: "A crate with that name already exists in this project.",
  already_linked: "That app is already linked to this crate.",
  prefix_in_use: "That variable prefix is already used by another crate linked to this app.",
  env_key_in_use: "A variable with one of those names already exists for this app.",
};
const conflict = (code: string) => new ApiError(409, code, { message: MESSAGES[code] });

// Database refusals (the limit and collision triggers of migration 00024) become
// fixed codes. Nothing from the error text is echoed.
function refusal(err: unknown): ApiError | null {
  const { code, constraint, message } = pgError(err);
  if (code === "23514") {
    if (message.includes("crate limit per project")) return conflict("project_limit");
    if (message.includes("crate limit on this platform")) return conflict("platform_limit");
    if (message.includes("storage budget")) return conflict("storage_budget");
    if (message.includes("crate link limit")) return conflict("link_limit");
    return null;
  }
  if (code === "23505") {
    if (constraint === "buckets_project_slug_uk") return conflict("name_in_use");
    if (constraint === "bucket_links_app_bucket_uk") return conflict("already_linked");
    if (constraint === "bucket_links_app_prefix_uk") return conflict("prefix_in_use");
    if (message.includes("env var named") || message.includes("set by a linked")) {
      return conflict("env_key_in_use");
    }
    return null;
  }
  // The project went away while this ran (a project delete won the race).
  if (code === "23503") return new ApiError(404, "not_found");
  return null;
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
  // An app of another project is "not found", same as a missing one.
  if (!a) throw new ApiError(404, "not_found");
  if (a.status !== "active") throw new ApiError(409, "app_deleting");
  return a;
}

// The default prefix is S3_. A second crate on the same app gets <CRATE>_S3_, so each link
// of an app has its own six names.
async function defaultPrefix(tx: Tx, appId: string, crate: string) {
  const [n] = await tx
    .select({ n: count() })
    .from(bucketLinks)
    .where(and(eq(bucketLinks.appId, appId), eq(bucketLinks.envPrefix, CrateDefaultEnvPrefix)));
  if ((n?.n ?? 0) === 0) return CrateDefaultEnvPrefix;
  const base = crate.toUpperCase().replace(/-/g, "_").slice(0, 21);
  return `${base}_${CrateDefaultEnvPrefix}`;
}

async function budget(projectId: string) {
  const [p] = await db()
    .select({ n: count() })
    .from(buckets)
    .where(eq(buckets.projectId, projectId));
  const [all] = await db()
    .select({ n: count(), quota: sum(buckets.quotaMb).mapWith(Number) })
    .from(buckets);
  const [l] = await db()
    .select({ n: count() })
    .from(bucketLinks)
    .where(eq(bucketLinks.projectId, projectId));
  return {
    used: p?.n ?? 0,
    limit: MaxCratesPerProject,
    links: { used: l?.n ?? 0, limit: MaxCrateLinksPerProject },
    platform: {
      used: all?.n ?? 0,
      limit: MaxCratesPlatform,
      quotaMbUsed: all?.quota ?? 0,
      quotaMbLimit: CratePlatformBudgetMB,
    },
  };
}

export const crateRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/crates",
    requireCan("crate.view"),
    input("param", projectParam),
    async (c) => {
      const project = c.get("project");
      const rows = await db()
        .select(columns)
        .from(buckets)
        .where(eq(buckets.projectId, project.id))
        .orderBy(asc(buckets.createdAt));
      const links = await linksFor(
        db(),
        project.id,
        rows.map((r) => r.id),
      );
      const src = await sourceApps(db(), rows);
      return c.json({
        crates: rows.map((r) =>
          present(r, links, r.sourceAppId ? (src.get(r.sourceAppId) ?? null) : null),
        ),
        budget: await budget(project.id),
      });
    },
  )
  .get(
    "/projects/:slug/crates/options",
    requireCan("crate.view"),
    input("param", projectParam),
    async (c) => {
      return c.json({
        quota: { minMb: CrateQuotaMinMB, maxMb: CrateQuotaMaxMB, defaultMb: CrateQuotaDefaultMB },
        limits: {
          perProject: MaxCratesPerProject,
          platform: MaxCratesPlatform,
          budgetMb: CratePlatformBudgetMB,
          linksPerProject: MaxCrateLinksPerProject,
        },
        budget: await budget(c.get("project").id),
      });
    },
  )
  .get(
    "/projects/:slug/crates/:crate",
    requireCan("crate.view"),
    input("param", crateParam),
    async (c) => {
      return c.json(await presentOne(db(), c.get("project").id, c.req.valid("param").crate));
    },
  )
  .post(
    "/projects/:slug/crates",
    requireCan("crate.add"),
    tooBig,
    input("param", projectParam),
    input("json", createInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");
      const quotaMb = body.quotaMb ?? CrateQuotaDefaultMB;
      try {
        const created = await db().transaction(async (tx) => {
          // A project delete locks this row FOR UPDATE; sharing it here makes the two
          // serialise (a create that loses finds the project gone).
          const [p] = await tx
            .select({ id: projects.id })
            .from(projects)
            .where(eq(projects.id, project.id))
            .for("share");
          if (!p) throw new ApiError(404, "not_found");
          const [row] = await tx
            .insert(buckets)
            .values({ projectId: project.id, slug: body.name, quotaMb, createdBy: user.id })
            .returning({ id: buckets.id });
          if (!row) throw new Error("crate insert returned no row");
          await queueCrate(tx, "crate_create", project.id, user.id, row.id);
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "crate.created",
            target: body.name,
            metadata: { crateId: row.id, quotaMb },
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
    "/projects/:slug/crates/:crate/retry",
    requireCan("crate.add"),
    input("param", crateParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").crate;
      const result = await db().transaction(async (tx) => {
        const row = await lockCrate(tx, project.id, slug);
        if (row.status !== "error") throw new ApiError(409, "not_in_error");
        await tx
          .update(buckets)
          .set({ status: "creating", error: null, updatedAt: new Date() })
          .where(eq(buckets.id, row.id));
        await queueCrate(tx, "crate_create", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "crate.retried",
          target: row.slug,
        });
        return presentOne(tx, project.id, slug);
      });
      return c.json(result);
    },
  )
  // The quota is approximate (Garage checks it when a write starts, so concurrent writes
  // can overshoot). The agent applies the new maxSize in its next reconcile pass.
  .patch(
    "/projects/:slug/crates/:crate/quota",
    requireCan("crate.quota"),
    tooBig,
    input("param", crateParam),
    input("json", quotaInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").crate;
      const { quotaMb } = c.req.valid("json");
      try {
        const result = await db().transaction(async (tx) => {
          const row = await lockCrate(tx, project.id, slug);
          if (row.status !== "ready") throw new ApiError(409, "not_ready");
          // Below what is stored, Garage would refuse every write at once.
          if (row.bytesUsed !== null && quotaMb * 1024 * 1024 < row.bytesUsed) {
            throw new ApiError(409, "below_usage", {
              message: "That is less than the crate already holds.",
            });
          }
          await tx
            .update(buckets)
            .set({ quotaMb, updatedAt: new Date() })
            .where(eq(buckets.id, row.id));
          // A system job (no requester): the reconcile pass writes the new maxSize to Garage.
          await tx.insert(jobs).values({ type: "crate_reconcile", payload: {}, projectId: null });
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "crate.quota_changed",
            target: row.slug,
            metadata: { from: row.quotaMb, to: quotaMb },
          });
          return presentOne(tx, project.id, slug);
        });
        return c.json(result);
      } catch (err) {
        throw refusal(err) ?? err;
      }
    },
  )
  // Typed name. The links go to `revoking` at once (their keys die before the purge, so
  // no app can write while the data is erased); the agent does the rest. No grace period.
  .delete(
    "/projects/:slug/crates/:crate",
    requireCan("crate.delete"),
    tooBig,
    input("param", crateParam),
    input("json", deleteInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").crate;
      const { confirm } = c.req.valid("json");
      await db().transaction(async (tx) => {
        // Not found comes before the confirmation check, so a typed name can never be
        // used to probe for a crate.
        const row = await lockCrate(tx, project.id, slug);
        if (confirm !== slug) throw new ApiError(400, "slug_mismatch");
        // Already deleting: queue again (the agent's handler is idempotent), so a delete
        // whose job failed can be retried.
        await tx
          .update(buckets)
          .set({ status: "deleting", updatedAt: new Date() })
          .where(eq(buckets.id, row.id));
        const revoked = await tx
          .update(bucketLinks)
          .set({ status: "revoking", updatedAt: new Date() })
          .where(eq(bucketLinks.bucketId, row.id))
          .returning({ id: bucketLinks.id });
        await queueCrate(tx, "crate_delete", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "crate.deleted",
          target: row.slug,
          metadata: { links: revoked.length },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  )
  .put(
    "/projects/:slug/crates/:crate/links/:app",
    requireCan("crate.link"),
    tooBig,
    input("param", linkParam),
    input("json", linkInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { crate: crateSlugParam, app: appSlug } = c.req.valid("param");
      const { envPrefix: wanted } = c.req.valid("json");
      try {
        const link = await db().transaction(async (tx) => {
          const row = await lockCrate(tx, project.id, crateSlugParam);
          if (row.status === "deleting") throw new ApiError(409, "deleting");
          if (row.status !== "ready") throw new ApiError(409, "not_ready");
          const a = await appInProject(tx, project.id, appSlug);
          const [existing] = await tx
            .select({
              id: bucketLinks.id,
              envPrefix: bucketLinks.envPrefix,
              status: bucketLinks.status,
            })
            .from(bucketLinks)
            .where(and(eq(bucketLinks.appId, a.id), eq(bucketLinks.bucketId, row.id)))
            .for("update");
          // A modulo.yml that owns the app's crates decides them.
          refuseManagedCrateLink(a);
          if (existing?.status === "revoking") throw new ApiError(409, "revoking");
          const prefix = wanted ?? existing?.envPrefix ?? (await defaultPrefix(tx, a.id, row.slug));
          let queued = false;
          if (existing) {
            // Same key, other names: no agent work. A failed link is tried again.
            const retry = existing.status === "failed";
            await tx
              .update(bucketLinks)
              .set({
                envPrefix: prefix,
                updatedAt: new Date(),
                ...(retry ? { status: "pending" } : {}),
              })
              .where(eq(bucketLinks.id, existing.id));
            if (retry) {
              await queueLink(tx, "crate_link", project.id, user.id, existing.id);
              queued = true;
            }
          } else {
            const [made] = await tx
              .insert(bucketLinks)
              .values({
                bucketId: row.id,
                appId: a.id,
                projectId: project.id,
                envPrefix: prefix,
                createdBy: user.id,
              })
              .returning({ id: bucketLinks.id });
            if (!made) throw new Error("link insert returned no row");
            await queueLink(tx, "crate_link", project.id, user.id, made.id);
            queued = true;
          }
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "crate.linked",
            target: row.slug,
            metadata: { app: a.slug, envPrefix: prefix, queued },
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
  // The row goes to `revoking` at once (the next deploy leaves the keys out); the agent
  // deletes the Garage key, so the app loses access immediately, and then the row.
  .delete(
    "/projects/:slug/crates/:crate/links/:app",
    requireCan("crate.link"),
    input("param", linkParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { crate: crateSlugParam, app: appSlug } = c.req.valid("param");
      const managedNote = await db().transaction(async (tx) => {
        const row = await lockCrate(tx, project.id, crateSlugParam);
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
          .select({ id: bucketLinks.id, envPrefix: bucketLinks.envPrefix })
          .from(bucketLinks)
          .where(and(eq(bucketLinks.appId, a.id), eq(bucketLinks.bucketId, row.id)))
          .for("update");
        if (!link) throw new ApiError(404, "not_found");
        // Revoking only reduces access, so an admin may do it even when the file owns
        // `crates`. A developer may not: the file decides.
        const managed = a.managedFields.includes("crates");
        if (managed && !allowed(c.get("role"), user.isPlatformAdmin, "crate.rotate")) {
          refuseManagedCrateLink(a);
        }
        // Revoking again is allowed: it queues the job again, so a failed one can be retried.
        await tx
          .update(bucketLinks)
          .set({ status: "revoking", updatedAt: new Date() })
          .where(eq(bucketLinks.id, link.id));
        await queueLink(tx, "crate_unlink", project.id, user.id, link.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "crate.unlinked",
          target: row.slug,
          metadata: { app: appSlug, envPrefix: link.envPrefix },
        });
        return managed;
      });
      return c.json(
        managedNote
          ? {
              ok: true as const,
              note: "modulo.yml still lists this crate for the app, so its next push may link it again.",
            }
          : { ok: true as const },
        202,
      );
    },
  )
  // Admin only. The agent makes the new key and seals it; this route takes and returns none.
  // The linked app picks it up on its next deploy; the old key lives until then (an hour at most).
  .post(
    "/projects/:slug/crates/:crate/links/:app/rotate",
    requireCan("crate.rotate"),
    input("param", linkParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { crate: crateSlugParam, app: appSlug } = c.req.valid("param");
      const result = await db().transaction(async (tx) => {
        const row = await lockCrate(tx, project.id, crateSlugParam);
        const [a] = await tx
          .select({ id: apps.id })
          .from(apps)
          .where(and(eq(apps.projectId, project.id), eq(apps.slug, appSlug)));
        if (!a) throw new ApiError(404, "not_found");
        const [link] = await tx
          .select({ id: bucketLinks.id, status: bucketLinks.status })
          .from(bucketLinks)
          .where(and(eq(bucketLinks.appId, a.id), eq(bucketLinks.bucketId, row.id)))
          .for("update");
        if (!link) throw new ApiError(404, "not_found");
        if (row.status !== "ready" || link.status !== "ready") throw new ApiError(409, "not_ready");
        const [open] = await tx
          .select({ id: jobs.id })
          .from(jobs)
          .where(
            and(
              eq(jobs.type, "crate_rotate"),
              sql`${jobs.payload}->>'link_id' = ${link.id}`,
              inArray(jobs.status, ["queued", "running"]),
            ),
          )
          .limit(1);
        if (open) throw new ApiError(409, "rotation_in_progress");
        await queueLink(tx, "crate_rotate", project.id, user.id, link.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "crate.key_rotated",
          target: row.slug,
          metadata: { app: appSlug },
        });
        return { queued: true as const, app: appSlug };
      });
      return c.json(result, 202);
    },
  )
  // Needs deploy.trigger as well as crate.link. Without deploy.approve each app only gets a
  // change request (the same gate as every deploy).
  .post(
    "/projects/:slug/crates/:crate/redeploy-linked",
    requireCan("crate.link"),
    input("param", crateParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      if (!allowed(c.get("role"), user.isPlatformAdmin, "deploy.trigger")) {
        return c.json({ error: "forbidden" as const, needs: MIN_ROLE["deploy.trigger"] }, 403);
      }
      const slug = c.req.valid("param").crate;
      const result = await db().transaction(async (tx) => {
        const row = await lockCrate(tx, project.id, slug);
        const linked = await tx
          .select({
            id: apps.id,
            slug: apps.slug,
            status: apps.status,
            currentDeploymentId: apps.currentDeploymentId,
          })
          .from(bucketLinks)
          .innerJoin(apps, eq(apps.id, bucketLinks.appId))
          .where(eq(bucketLinks.bucketId, row.id))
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
          queued.push(a.slug);
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "deploy.redeploy",
            target: a.slug,
            metadata: { deploymentId: r.id, viaCrate: row.slug },
          });
        }
        return { queued, requested, skipped };
      });
      return c.json(result, 202);
    },
  );
