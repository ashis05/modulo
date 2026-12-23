import { and, asc, eq, inArray, isNotNull, isNull, or, sql } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import {
  CrateEnvAccessKeyID,
  CrateEnvBucket,
  CrateEnvEndpoint,
  CrateEnvForcePathStyle,
  CrateEnvRegion,
  CrateEnvSecretKey,
} from "../../shared/contracts";
import { audit } from "../audit";
import {
  apps,
  bucketLinks,
  buckets,
  databaseLinks,
  databases,
  db,
  envVars,
  projects,
  type Tx,
  users,
} from "../db";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { limit } from "../ratelimit";
import { ApiError, slugSchema } from "../rules";
import { sealAll } from "../seal";
import { findApp } from "./apps";

// Limits from the plan: 100 keys, 32 KB a value, 256 KB a request.
const MAX_VARS = 100;
const MAX_VALUE_BYTES = 32 * 1024;
const MAX_BODY_BYTES = 256 * 1024;

// And a total per scope (the project level, and each app on its own): 200
// variables and 48 KB of plaintext (the agent must be able to hide every value of
// a full app, the old values of its running container too). Only sealed values are stored, so the
// plaintext size is worked out from the sealed size (a sealed box adds 48 bytes).
export const MAX_SCOPE_VARS = 200;
export const MAX_SCOPE_BYTES = 48 * 1024;
const SEAL_OVERHEAD = 48;

// Names the platform sets itself. The env_vars CHECK refuses them too; this
// says why in plain words instead of a database error.
const RESERVED = new Set(["PORT", "HOSTNAME"]);

// The six name suffixes a crate link adds to its prefix (contracts.CrateEnvNames).
const CRATE_SUFFIXES = [
  CrateEnvEndpoint,
  CrateEnvRegion,
  CrateEnvBucket,
  CrateEnvAccessKeyID,
  CrateEnvSecretKey,
  CrateEnvForcePathStyle,
];

const envKey = z
  .string()
  .max(128)
  .regex(
    /^[A-Za-z_][A-Za-z0-9_]*$/,
    "Use letters, digits and underscores, and don't start with a digit",
  )
  .refine((k) => !RESERVED.has(k) && !k.startsWith("MODULO_"), "That name is reserved by modulo");

// Messages here are fixed strings. zod issues never echo the input value, so a
// refused request can't leak a secret into the response.
const putInput = z.object({
  vars: z
    .array(
      z.object({
        key: envKey,
        value: z
          .string()
          .refine(
            (v) => Buffer.byteLength(v, "utf8") <= MAX_VALUE_BYTES,
            "A value can be up to 32 KB",
          ),
      }),
    )
    .min(1)
    .max(MAX_VARS)
    .refine((vs) => new Set(vs.map((v) => v.key)).size === vs.length, "Each name can appear once"),
});

const projectParam = z.object({ slug: z.string() });
const appParam = projectParam.extend({ app: slugSchema });

const tooBig = bodyLimit({
  maxSize: MAX_BODY_BYTES,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// Explicit columns: the sealed bytes are never selected for a response.
const listColumns = {
  key: envVars.key,
  appId: envVars.appId,
  updatedAt: envVars.updatedAt,
  updatedBy: users.login,
};

type Row = { key: string; appId: string | null; updatedAt: Date; updatedBy: string | null };

function present(r: Row) {
  return {
    key: r.key,
    scope: r.appId ? ("app" as const) : ("project" as const),
    set: true as const,
    updatedAt: r.updatedAt,
    updatedBy: r.updatedBy,
  };
}

// The env_vars trigger refuses a name that a linked database sets. Say so
// in a fixed message; the name is a variable name, never a value.
async function refuseLinked<T>(run: () => Promise<T>): Promise<T> {
  try {
    return await run();
  } catch (err) {
    const e = err as {
      code?: string;
      message?: string;
      cause?: { code?: string; message?: string };
    };
    const inner = e?.cause?.code ? e.cause : e;
    const m = /^([A-Za-z_][A-Za-z0-9_]*) is set by a linked database$/.exec(inner?.message ?? "");
    if (inner?.code === "23505" && m) {
      throw new ApiError(409, "set_by_database", {
        key: m[1],
        message: `${m[1]} is set by a linked database`,
      });
    }
    throw err;
  }
}

// Variables a linked database sets for this app: name and database only, never
// a value (the URL is built by the agent at deploy time).
async function listLinks(appId: string) {
  const rows = await db()
    .select({ key: databaseLinks.envKey, database: databases.slug, kind: databases.kind })
    .from(databaseLinks)
    .innerJoin(databases, eq(databases.id, databaseLinks.databaseId))
    .where(eq(databaseLinks.appId, appId))
    .orderBy(asc(databaseLinks.envKey));
  return rows.map((r) => ({
    key: r.key,
    scope: "database" as const,
    readOnly: true as const,
    database: r.database,
    kind: r.kind,
    label: `Set by database ${r.database}`,
  }));
}

// Variables a linked crate sets for this app: the crate, the prefix and the six NAMES, never
// a value. The key and its secret exist only sealed, and reach the app at deploy time.
async function listCrateLinks(appId: string) {
  const rows = await db()
    .select({
      crate: buckets.slug,
      envPrefix: bucketLinks.envPrefix,
      status: bucketLinks.status,
    })
    .from(bucketLinks)
    .innerJoin(buckets, eq(buckets.id, bucketLinks.bucketId))
    .where(eq(bucketLinks.appId, appId))
    .orderBy(asc(buckets.slug), asc(bucketLinks.envPrefix));
  return rows.map((r) => ({
    crate: r.crate,
    envPrefix: r.envPrefix,
    status: r.status,
    keys: CRATE_SUFFIXES.map((s) => r.envPrefix + s),
  }));
}

async function listProject(projectId: string) {
  return db()
    .select(listColumns)
    .from(envVars)
    .leftJoin(users, eq(users.id, envVars.createdBy))
    .where(and(eq(envVars.projectId, projectId), isNull(envVars.appId)))
    .orderBy(asc(envVars.key));
}

async function listApp(projectId: string, appId: string) {
  // The app's own rows plus the project rows it inherits.
  return db()
    .select(listColumns)
    .from(envVars)
    .leftJoin(users, eq(users.id, envVars.createdBy))
    .where(
      and(eq(envVars.projectId, projectId), or(isNull(envVars.appId), eq(envVars.appId, appId))),
    )
    .orderBy(asc(envVars.key), asc(envVars.appId));
}

// Apps with a live deployment that don't override every changed key, so the
// change takes effect for them only at their next deploy.
async function affectedApps(projectId: string, keys: string[]): Promise<string[]> {
  const live = await db()
    .select({ id: apps.id, slug: apps.slug })
    .from(apps)
    .where(and(eq(apps.projectId, projectId), isNotNull(apps.currentDeploymentId)));
  if (live.length === 0) return [];
  const overrides = await db()
    .select({ appId: envVars.appId, key: envVars.key })
    .from(envVars)
    .where(
      and(
        eq(envVars.projectId, projectId),
        inArray(envVars.key, keys),
        inArray(
          envVars.appId,
          live.map((a) => a.id),
        ),
      ),
    );
  return live
    .filter((a) => {
      const own = new Set(overrides.filter((o) => o.appId === a.id).map((o) => o.key));
      return keys.some((k) => !own.has(k));
    })
    .map((a) => a.slug)
    .sort();
}

// Refuses a write that would leave the scope over the cap AND bigger than it is now.
// Someone already over the cap (rows from before it existed) can still delete, and
// can still replace a value with a smaller one. The parent row (the project, or the
// app) is locked first, so parallel writes to one scope take turns and cannot each
// pass the check. FOR NO KEY UPDATE does not block inserts of rows that point at it.
async function enforceScopeCap(
  tx: Tx,
  projectId: string,
  appId: string | null,
  incoming: Array<{ key: string; plain: number }>,
) {
  if (appId)
    await tx.select({ id: apps.id }).from(apps).where(eq(apps.id, appId)).for("no key update");
  else
    await tx
      .select({ id: projects.id })
      .from(projects)
      .where(eq(projects.id, projectId))
      .for("no key update");
  const rows = await tx
    .select({ key: envVars.key, len: sql<number>`octet_length(${envVars.sealedValue})::int` })
    .from(envVars)
    .where(
      and(
        eq(envVars.projectId, projectId),
        appId ? eq(envVars.appId, appId) : isNull(envVars.appId),
      ),
    );
  const plain = (len: number) => Math.max(0, len - SEAL_OVERHEAD);
  const have = new Map(rows.map((r) => [r.key, plain(r.len)]));
  const now = { n: have.size, bytes: [...have.values()].reduce((a, b) => a + b, 0) };
  const after = new Map(have);
  for (const v of incoming) after.set(v.key, v.plain);
  const next = { n: after.size, bytes: [...after.values()].reduce((a, b) => a + b, 0) };
  const over = next.n > MAX_SCOPE_VARS || next.bytes > MAX_SCOPE_BYTES;
  if (over && (next.n > now.n || next.bytes > now.bytes)) {
    throw new ApiError(409, "env_limit", {
      message: `${appId ? "An app" : "A project"} can hold up to ${MAX_SCOPE_VARS} variables and ${MAX_SCOPE_BYTES / 1024} KB of values in total`,
    });
  }
}

async function upsert(
  tx: Tx,
  projectId: string,
  appId: string | null,
  userId: string,
  vars: Array<{ key: string; value: string }>,
) {
  const { sealed, keyId } = await sealAll(vars.map((v) => v.value));
  await enforceScopeCap(
    tx,
    projectId,
    appId,
    vars.map((v, i) => ({ key: v.key, plain: (sealed[i] as Uint8Array).length - SEAL_OVERHEAD })),
  );
  for (const [i, v] of vars.entries()) {
    const row = {
      projectId,
      appId,
      key: v.key,
      sealedValue: Buffer.from(sealed[i] as Uint8Array),
      keyId,
      createdBy: userId,
    };
    // createdBy tracks the last writer: it is what the UI shows as "updated by".
    const set = {
      sealedValue: row.sealedValue,
      keyId,
      createdBy: userId,
      updatedAt: new Date(),
    };
    if (appId) {
      await tx
        .insert(envVars)
        .values(row)
        .onConflictDoUpdate({
          target: [envVars.appId, envVars.key],
          targetWhere: isNotNull(envVars.appId),
          set,
        });
    } else {
      await tx
        .insert(envVars)
        .values(row)
        .onConflictDoUpdate({
          target: [envVars.projectId, envVars.key],
          targetWhere: isNull(envVars.appId),
          set,
        });
    }
  }
}

export const envRoutes = new Hono<Env>()
  // ---- project level -------------------------------------------------------
  .get(
    "/projects/:slug/env",
    requireCan("project.view"),
    input("param", projectParam),
    async (c) => {
      const rows = await listProject(c.get("project").id);
      return c.json({ vars: rows.map(present) });
    },
  )
  .put(
    "/projects/:slug/env",
    requireCan("env.edit"),
    limit("envwrite", "user"),
    tooBig,
    input("param", projectParam),
    input("json", putInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { vars } = c.req.valid("json");
      await refuseLinked(() =>
        db().transaction(async (tx) => {
          await upsert(tx, project.id, null, user.id, vars);
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "env.set",
            target: null,
            // Names only, never values.
            metadata: { scope: "project", keys: vars.map((v) => v.key) },
          });
        }),
      );
      const keys = vars.map((v) => v.key);
      return c.json({ ok: true as const, affectedApps: await affectedApps(project.id, keys) });
    },
  )
  .delete(
    "/projects/:slug/env/:key",
    requireCan("env.edit"),
    limit("envwrite", "user"),
    input("param", projectParam.extend({ key: envKey })),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { key } = c.req.valid("param");
      const gone = await db().transaction(async (tx) => {
        const rows = await tx
          .delete(envVars)
          .where(
            and(eq(envVars.projectId, project.id), isNull(envVars.appId), eq(envVars.key, key)),
          )
          .returning({ id: envVars.id });
        if (rows.length === 0) return false;
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "env.delete",
          metadata: { scope: "project", keys: [key] },
        });
        return true;
      });
      if (!gone) return c.json({ error: "not_found" as const }, 404);
      return c.json({ ok: true as const, affectedApps: await affectedApps(project.id, [key]) });
    },
  )
  // ---- app level -----------------------------------------------------------
  .get(
    "/projects/:slug/apps/:app/env",
    requireCan("project.view"),
    input("param", appParam),
    async (c) => {
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const rows = await listApp(project.id, found.id);
      return c.json({
        vars: rows.map(present),
        links: await listLinks(found.id),
        crateLinks: await listCrateLinks(found.id),
      });
    },
  )
  .put(
    "/projects/:slug/apps/:app/env",
    requireCan("env.edit"),
    limit("envwrite", "user"),
    tooBig,
    input("param", appParam),
    input("json", putInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const { vars } = c.req.valid("json");
      const live = await refuseLinked(() =>
        db().transaction(async (tx) => {
          await upsert(tx, project.id, found.id, user.id, vars);
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "env.set",
            target: found.slug,
            metadata: { scope: "app", app: found.slug, keys: vars.map((v) => v.key) },
          });
          return isLive(tx, found.id);
        }),
      );
      return c.json({ ok: true as const, needsRedeploy: live });
    },
  )
  .delete(
    "/projects/:slug/apps/:app/env/:key",
    requireCan("env.edit"),
    limit("envwrite", "user"),
    input("param", appParam.extend({ key: envKey })),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { app, key } = c.req.valid("param");
      const found = await findApp(project.id, app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const result = await db().transaction(async (tx) => {
        const rows = await tx
          .delete(envVars)
          .where(
            and(
              eq(envVars.projectId, project.id),
              eq(envVars.appId, found.id),
              eq(envVars.key, key),
            ),
          )
          .returning({ id: envVars.id });
        if (rows.length === 0) return null;
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "env.delete",
          target: found.slug,
          metadata: { scope: "app", app: found.slug, keys: [key] },
        });
        return { live: await isLive(tx, found.id) };
      });
      if (!result) return c.json({ error: "not_found" as const }, 404);
      return c.json({ ok: true as const, needsRedeploy: result.live });
    },
  );

async function isLive(tx: Tx, appId: string): Promise<boolean> {
  const [row] = await tx
    .select({ d: apps.currentDeploymentId })
    .from(apps)
    .where(eq(apps.id, appId));
  return row?.d != null;
}
