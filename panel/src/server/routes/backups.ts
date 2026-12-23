import { and, desc, eq, inArray, sql } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import {
  type BackupRestorePayload,
  type BackupRunPayload,
  type BackupTestPayload,
  RestoreMaxAttempts,
} from "../../shared/contracts";
import { isAgeRecipient, recipientFingerprint } from "../agerecipient";
import { audit } from "../audit";
import { nextBackupAt } from "../backupslot";
import { defaultBackupPrefix } from "../config";
import {
  backups,
  databases,
  db,
  jobs,
  projectBackupTargets,
  restoreRequests,
  type Tx,
} from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan } from "../middleware";
import { allowed } from "../permissions";
import { limit } from "../ratelimit";
import { ApiError } from "../rules";
import { currentAgentKey } from "./agentkey";
import { databaseSlug } from "./databases";

// A project's backup target: the user's own S3 bucket (Cloudflare R2) and the age
// PUBLIC key their backups are encrypted to.
//
// Rules this file keeps:
// - The S3 credentials are sealed IN THE BROWSER to the agent's key. The panel
//   stores the bytes and cannot open them. No route returns them, sealed or not:
//   every select names its columns and the response types have no field for them.
// - The age private key never reaches the server. Only the public key is sent.
// - The panel never talks to the bucket. "Test connection" inserts a job.
// - No log line, audit row or error carries a credential, a key or a bucket name:
//   the audit says which fields changed, never their values.
// - Every handler starts with requireCan(), writes its audit row in the same
//   transaction as the change, and takes a rate limit group from ratelimit.ts.

const projectParam = z.object({ slug: z.string() });
const databaseParam = projectParam.extend({ db: databaseSlug });

// ---- response shapes ------------------------------------------------------

// What a project member who may only VIEW backups (developer) sees: whether
// backups are set up and how they are doing. Where the bucket is and what it is
// called are not shown to them (the R2 endpoint holds the owner's Cloudflare
// account id).
export type BackupTargetSummary = {
  configured: true;
  enabled: boolean;
  includeRedis: boolean;
  recipientFingerprint: string;
  test: BackupTestState;
  // True while a "Test connection" job is queued or running.
  testing: boolean;
  updatedAt: string;
};

// What an admin sees: everything above plus the settings (never the credentials).
export type BackupTargetDetail = BackupTargetSummary & {
  endpoint: string;
  bucket: string;
  prefix: string;
  // The PUBLIC key (age1...), so the form can save other settings without asking for it again.
  ageRecipient: string;
  hasCredentials: true;
};

export type BackupTestState = {
  // null: not tested since the settings last changed. Backups do not run until true.
  ok: boolean | null;
  testedAt: string | null;
  // A fixed code (contracts BackupErr*) when ok is false.
  errorCode: string | null;
};

export type BackupTargetView = { configured: false } | BackupTargetSummary | BackupTargetDetail;

// ---- input ----------------------------------------------------------------

// A sealed box adds 48 bytes. The plaintext is {"access_key_id":..,"secret_access_key":..}:
// at least about 45 bytes and, with generous keys, well under 1 KiB. The panel cannot
// open the box, so this only rules out junk: strict base64 of a plausible length.
const SEAL_OVERHEAD = 48;
const MIN_SEALED = SEAL_OVERHEAD + 40;
const MAX_SEALED = SEAL_OVERHEAD + 1024;
export function sealedBytes(b64: string): Buffer | null {
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(b64) || b64.length % 4 !== 0) return null;
  const buf = Buffer.from(b64, "base64");
  if (buf.toString("base64") !== b64) return null;
  return buf.length >= MIN_SEALED && buf.length <= MAX_SEALED ? buf : null;
}

const IPV4 = /^\d{1,3}(\.\d{1,3}){3}$/;

// https://host[:port], no userinfo, no path, a real DNS name (never an IP literal, a
// single-label name or localhost: the agent sits on internal networks). The agent also
// refuses private addresses at dial time, so a name that resolves to one is refused too.
// Returns the normalised origin, or null.
export function normaliseEndpoint(raw: string): string | null {
  if (raw.length > 300 || /\s/.test(raw)) return null;
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return null;
  }
  if (u.protocol !== "https:" || u.username || u.password || u.search || u.hash) return null;
  if (u.pathname !== "/") return null;
  const host = u.hostname;
  if (host.startsWith("[") || IPV4.test(host) || !host.includes(".") || host === "localhost") {
    return null;
  }
  if (host.endsWith(".") || host.endsWith(".local") || host.endsWith(".internal")) return null;
  if (!/^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$/.test(host)) return null;
  const port = u.port ? `:${u.port}` : "";
  if (u.port && (Number(u.port) < 1 || Number(u.port) > 65535)) return null;
  return `https://${host}${port}`;
}

const BUCKET = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;
export function validBucket(b: string): boolean {
  return BUCKET.test(b) && !b.includes("..") && !IPV4.test(b);
}

// "modulo/" by default. Always ends in "/", never starts with one, no "..", no "//".
export function normalisePrefix(raw: string | undefined): string | null {
  const p = (raw ?? "").trim();
  if (p === "") return defaultBackupPrefix();
  const withSlash = p.endsWith("/") ? p : `${p}/`;
  if (withSlash.length > 128 || !/^[A-Za-z0-9._-]+(\/[A-Za-z0-9._-]+)*\/$/.test(withSlash)) {
    return null;
  }
  if (withSlash.includes("..")) return null;
  return withSlash;
}

const credentialsInput = z.object({
  // base64 of a sealed box made in the browser.
  sealed: z.string().min(1).max(4096),
  keyId: z.string().min(1).max(64),
});

export const targetInput = z.object({
  endpoint: z.string().max(300),
  bucket: z.string().max(80),
  prefix: z.string().max(130).optional(),
  includeRedis: z.boolean().default(false),
  enabled: z.boolean().default(true),
  ageRecipient: z.string().max(100),
  // Required for a new target and whenever the endpoint changes; otherwise the saved
  // credentials stay.
  credentials: credentialsInput.optional(),
});

const removeInput = z.object({ confirm: z.string().max(200) });

const tooBig = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// ---- helpers --------------------------------------------------------------

type Q = Tx | ReturnType<typeof db>;

// Explicit columns: sealed_credentials and key_id are never selected by a read route.
const columns = {
  endpoint: projectBackupTargets.endpoint,
  bucket: projectBackupTargets.bucket,
  prefix: projectBackupTargets.prefix,
  includeRedis: projectBackupTargets.includeRedis,
  enabled: projectBackupTargets.enabled,
  ageRecipient: projectBackupTargets.ageRecipient,
  recipientFingerprint: projectBackupTargets.recipientFingerprint,
  configRev: projectBackupTargets.configRev,
  testedAt: projectBackupTargets.testedAt,
  testOk: projectBackupTargets.testOk,
  testErrorCode: projectBackupTargets.testErrorCode,
  updatedAt: projectBackupTargets.updatedAt,
};

async function testing(q: Q, projectId: string): Promise<boolean> {
  const rows = await q
    .select({ id: jobs.id })
    .from(jobs)
    .where(
      and(
        eq(jobs.type, "backup_test"),
        eq(jobs.projectId, projectId),
        inArray(jobs.status, ["queued", "running"]),
      ),
    )
    .limit(1);
  return rows.length > 0;
}

async function present(q: Q, projectId: string, detail: boolean): Promise<BackupTargetView> {
  const [r] = await q
    .select(columns)
    .from(projectBackupTargets)
    .where(eq(projectBackupTargets.projectId, projectId));
  if (!r) return { configured: false };
  const summary: BackupTargetSummary = {
    configured: true,
    enabled: r.enabled,
    includeRedis: r.includeRedis,
    recipientFingerprint: r.recipientFingerprint,
    test: {
      ok: r.testOk,
      testedAt: r.testedAt ? r.testedAt.toISOString() : null,
      errorCode: r.testErrorCode,
    },
    testing: await testing(q, projectId),
    updatedAt: r.updatedAt.toISOString(),
  };
  if (!detail) return summary;
  return {
    ...summary,
    endpoint: r.endpoint,
    bucket: r.bucket,
    prefix: r.prefix,
    ageRecipient: r.ageRecipient,
    hasCredentials: true,
  };
}

// ---- the list and restore --------------------------------------------------------

const LIST_MAX = 100;
// The databases_limits trigger (migration 5): a project may have 4.
const PROJECT_DATABASE_LIMIT = 4;
// What the user types to start a restore into a scratch database.
export const RESTORE_WORD = "restore";

const backupColumns = {
  id: backups.id,
  kind: backups.kind,
  status: backups.status,
  databaseSlug: backups.databaseSlug,
  databaseKind: backups.databaseKind,
  engineVersion: backups.engineVersion,
  sizeBytes: backups.sizeBytes,
  recipientFingerprint: backups.recipientFingerprint,
  errorCode: backups.errorCode,
  createdAt: backups.createdAt,
  finishedAt: backups.finishedAt,
};

type BackupRow = {
  id: string;
  kind: string;
  status: string;
  databaseSlug: string;
  databaseKind: string;
  engineVersion: string | null;
  sizeBytes: number | null;
  recipientFingerprint: string | null;
  errorCode: string | null;
  createdAt: Date;
  finishedAt: Date | null;
};

function presentBackup(b: BackupRow, currentFingerprint: string | null, canRestore: boolean) {
  return {
    id: b.id,
    kind: b.kind as "daily" | "weekly" | "final" | "manual",
    status: b.status as "queued" | "running" | "done" | "failed" | "pruned",
    databaseSlug: b.databaseSlug,
    databaseKind: b.databaseKind as "postgres" | "redis",
    engineVersion: b.engineVersion,
    sizeBytes: b.sizeBytes,
    recipientFingerprint: b.recipientFingerprint,
    // True when this backup was encrypted to another key than the one saved now:
    // the page highlights it, because the old private key is the one that opens it.
    otherKey:
      b.recipientFingerprint !== null &&
      currentFingerprint !== null &&
      b.recipientFingerprint !== currentFingerprint,
    errorCode: b.errorCode,
    createdAt: b.createdAt.toISOString(),
    finishedAt: b.finishedAt ? b.finishedAt.toISOString() : null,
    // Whether the "Restore" button applies: a finished Postgres backup, for someone who may.
    restorable: canRestore && b.status === "done" && b.databaseKind === "postgres",
  };
}

async function targetState(q: Q, projectId: string) {
  const [t] = await q
    .select({
      enabled: projectBackupTargets.enabled,
      testOk: projectBackupTargets.testOk,
      includeRedis: projectBackupTargets.includeRedis,
      fingerprint: projectBackupTargets.recipientFingerprint,
    })
    .from(projectBackupTargets)
    .where(eq(projectBackupTargets.projectId, projectId));
  return t ?? null;
}

// The private key, sealed in the browser: {"private_key":"AGE-SECRET-KEY-1..."} is
// about 100 bytes plus the 48 byte box. The panel cannot open it, so this only rules
// out junk: strict base64 of a plausible length.
const MIN_RESTORE_SEALED = SEAL_OVERHEAD + 80;
const MAX_RESTORE_SEALED = SEAL_OVERHEAD + 400;
export function restoreSealedBytes(b64: string): Buffer | null {
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(b64) || b64.length % 4 !== 0) return null;
  const buf = Buffer.from(b64, "base64");
  if (buf.toString("base64") !== b64) return null;
  return buf.length >= MIN_RESTORE_SEALED && buf.length <= MAX_RESTORE_SEALED ? buf : null;
}

export const restoreInput = z.object({
  backupId: z.string().uuid(),
  target: z.enum(["scratch", "same"]),
  // "restore" for a scratch database.
  confirm: z.string().max(40),
  key: z.object({ sealed: z.string().min(1).max(2048), keyId: z.string().min(1).max(64) }),
});

const tooBigRestore = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

export const backupRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/backup-target",
    requireCan("backup.view"),
    input("param", projectParam),
    async (c) => {
      const project = c.get("project");
      const manage = allowed(c.get("role"), c.get("user").isPlatformAdmin, "backup.manage");
      c.header("cache-control", "no-store");
      return c.json(await present(db(), project.id, manage));
    },
  )
  .put(
    "/projects/:slug/backup-target",
    requireCan("backup.manage"),
    limit("backup-write", "user"),
    tooBig,
    input("param", projectParam),
    input("json", targetInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");

      const endpoint = normaliseEndpoint(body.endpoint);
      if (!endpoint) throw new ApiError(400, "invalid_endpoint");
      if (!validBucket(body.bucket)) throw new ApiError(400, "invalid_bucket");
      const prefix = normalisePrefix(body.prefix);
      if (!prefix) throw new ApiError(400, "invalid_prefix");
      const recipient = body.ageRecipient.trim();
      if (!isAgeRecipient(recipient)) throw new ApiError(400, "invalid_recipient");
      const fingerprint = recipientFingerprint(recipient);

      let creds: { sealed: Buffer; keyId: string } | null = null;
      if (body.credentials) {
        const sealed = sealedBytes(body.credentials.sealed);
        if (!sealed) throw new ApiError(400, "invalid_credentials");
        // The browser sealed to a key the agent has since replaced: seal again.
        const key = await currentAgentKey();
        if (!key) throw new ApiError(503, "agent_key_missing");
        if (body.credentials.keyId !== key.keyId) throw new ApiError(409, "key_changed");
        creds = { sealed, keyId: key.keyId };
      }

      const result = await db().transaction(async (tx) => {
        const [existing] = await tx
          .select({
            endpoint: projectBackupTargets.endpoint,
            bucket: projectBackupTargets.bucket,
            prefix: projectBackupTargets.prefix,
            ageRecipient: projectBackupTargets.ageRecipient,
          })
          .from(projectBackupTargets)
          .where(eq(projectBackupTargets.projectId, project.id))
          .for("update");

        // Credentials are needed for a new target, and when the endpoint changes
        // (the saved ones must not be sent to a host the owner never gave them to).
        if (!creds && (!existing || existing.endpoint !== endpoint)) {
          throw new ApiError(400, "credentials_required");
        }

        const changed: string[] = [];
        if (!existing || existing.endpoint !== endpoint) changed.push("endpoint");
        if (!existing || existing.bucket !== body.bucket) changed.push("bucket");
        if (!existing || existing.prefix !== prefix) changed.push("prefix");
        if (!existing || existing.ageRecipient !== recipient) changed.push("recipient");
        if (creds) changed.push("credentials");

        if (!existing) {
          if (!creds) throw new ApiError(400, "credentials_required");
          try {
            await tx.insert(projectBackupTargets).values({
              projectId: project.id,
              endpoint,
              bucket: body.bucket,
              prefix,
              sealedCredentials: creds.sealed,
              keyId: creds.keyId,
              ageRecipient: recipient,
              recipientFingerprint: fingerprint,
              includeRedis: body.includeRedis,
              enabled: body.enabled,
              updatedBy: user.id,
            });
          } catch (err) {
            if (isUniqueViolation(err)) throw new ApiError(409, "conflict");
            throw err;
          }
        } else {
          // Any change that could point backups somewhere new, or at the same place
          // with other keys, bumps the revision and clears the test: backups stop
          // until a new test passes, and a slow test of the old settings cannot mark
          // the new ones as tested (the agent stores a result only for its revision).
          const moves = changed.length > 0;
          await tx
            .update(projectBackupTargets)
            .set({
              endpoint,
              bucket: body.bucket,
              prefix,
              ageRecipient: recipient,
              recipientFingerprint: fingerprint,
              includeRedis: body.includeRedis,
              enabled: body.enabled,
              updatedBy: user.id,
              updatedAt: new Date(),
              ...(creds ? { sealedCredentials: creds.sealed, keyId: creds.keyId } : {}),
              ...(moves
                ? {
                    configRev: sql`${projectBackupTargets.configRev} + 1`,
                    testedAt: null,
                    testOk: null,
                    testErrorCode: null,
                  }
                : {}),
            })
            .where(eq(projectBackupTargets.projectId, project.id));
        }
        // Names of the fields that changed, never a value.
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "backup.target_set",
          target: project.slug,
          metadata: { created: !existing, changed },
        });
        return present(tx, project.id, true);
      });
      c.header("cache-control", "no-store");
      return c.json(result, 200);
    },
  )
  .delete(
    "/projects/:slug/backup-target",
    requireCan("backup.manage"),
    limit("backup-write", "user"),
    input("param", projectParam),
    input("json", removeInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      // Typed confirmation: the project's slug.
      if (c.req.valid("json").confirm !== project.slug) {
        throw new ApiError(400, "confirmation_mismatch");
      }
      await db().transaction(async (tx) => {
        const gone = await tx
          .delete(projectBackupTargets)
          .where(eq(projectBackupTargets.projectId, project.id))
          .returning({ projectId: projectBackupTargets.projectId });
        if (gone.length === 0) throw new ApiError(404, "not_found");
        // Backups waiting for a bucket that is gone end now; history stays, and the
        // objects already in the bucket are never touched (they are the owner's).
        await tx
          .update(backups)
          .set({ status: "failed", errorCode: "not_configured", finishedAt: new Date() })
          .where(and(eq(backups.projectId, project.id), eq(backups.status, "queued")));
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "backup.target_removed",
          target: project.slug,
          metadata: {},
        });
      });
      return c.json({ ok: true as const }, 200);
    },
  )
  .post(
    "/projects/:slug/backup-target/test",
    requireCan("backup.manage"),
    limit("backup-test", "user"),
    input("param", projectParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const queued = await db().transaction(async (tx) => {
        const [t] = await tx
          .select({ projectId: projectBackupTargets.projectId })
          .from(projectBackupTargets)
          .where(eq(projectBackupTargets.projectId, project.id))
          .for("update");
        if (!t) throw new ApiError(409, "no_target");
        // One test at a time: the row lock makes the check and the insert one step.
        if (await testing(tx, project.id)) return false;
        const payload: BackupTestPayload = { project_id: project.id };
        await tx.insert(jobs).values({
          type: "backup_test",
          payload,
          projectId: project.id,
          requestedBy: user.id,
        });
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "backup.test_requested",
          target: project.slug,
          metadata: {},
        });
        return true;
      });
      return c.json({ ok: true as const, queued }, 202);
    },
  )
  // "Back up now": a manual backup of one database. It only writes the backups row
  // and the job; the agent re-checks the role, claims the row and does the work.
  // The list and restore routes are below.
  .post(
    "/projects/:slug/databases/:db/backups",
    requireCan("backup.manage"),
    limit("backup-run", "project"),
    input("param", databaseParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").db;
      try {
        const backupId = await db().transaction(async (tx) => {
          const [t] = await tx
            .select({
              enabled: projectBackupTargets.enabled,
              testOk: projectBackupTargets.testOk,
              includeRedis: projectBackupTargets.includeRedis,
            })
            .from(projectBackupTargets)
            .where(eq(projectBackupTargets.projectId, project.id))
            .for("share");
          if (!t) throw new ApiError(409, "no_target");
          if (!t.enabled) throw new ApiError(409, "target_disabled");
          if (t.testOk !== true) throw new ApiError(409, "target_untested");
          const [d] = await tx
            .select({
              id: databases.id,
              slug: databases.slug,
              kind: databases.kind,
              version: databases.version,
              status: databases.status,
            })
            .from(databases)
            .where(and(eq(databases.projectId, project.id), eq(databases.slug, slug)))
            .for("update");
          if (!d) throw new ApiError(404, "not_found");
          if (d.status !== "ready") throw new ApiError(409, "not_ready");
          if (d.kind === "redis" && !t.includeRedis) throw new ApiError(409, "redis_not_included");
          // The partial unique index (one queued or running backup per database)
          // refuses a second one: that is the "already running" answer below.
          const [b] = await tx
            .insert(backups)
            .values({
              projectId: project.id,
              databaseId: d.id,
              databaseSlug: d.slug,
              databaseKind: d.kind,
              engineVersion: d.version,
              kind: "manual",
              requestedBy: user.id,
            })
            .returning({ id: backups.id });
          if (!b) throw new ApiError(503, "unavailable");
          const payload: BackupRunPayload = { backup_id: b.id };
          await tx.insert(jobs).values({
            type: "backup_run",
            payload,
            projectId: project.id,
            requestedBy: user.id,
          });
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "backup.requested",
            target: d.slug,
            metadata: { backupId: b.id },
          });
          return b.id;
        });
        return c.json({ ok: true as const, backupId }, 202);
      } catch (err) {
        if (isUniqueViolation(err)) throw new ApiError(409, "backup_running");
        throw err;
      }
    },
  )
  // ---- the list, restore and its progress ----------------------------------------
  //
  // The list never returns an object key, a sha256 or a requester: a developer sees
  // when, how big, how it went and which key it was encrypted to.
  .get(
    "/projects/:slug/databases/:db/backups",
    requireCan("backup.view"),
    input("param", databaseParam),
    async (c) => {
      const project = c.get("project");
      const slug = c.req.valid("param").db;
      const [d] = await db()
        .select({
          id: databases.id,
          slug: databases.slug,
          kind: databases.kind,
          status: databases.status,
        })
        .from(databases)
        .where(and(eq(databases.projectId, project.id), eq(databases.slug, slug)));
      if (!d) throw new ApiError(404, "not_found");
      const target = await targetState(db(), project.id);
      const rows = await db()
        .select(backupColumns)
        .from(backups)
        .where(and(eq(backups.projectId, project.id), eq(backups.databaseId, d.id)))
        .orderBy(desc(backups.createdAt), desc(backups.id))
        .limit(LIST_MAX);
      const open = rows.some((b) => b.status === "queued" || b.status === "running");
      const manage = allowed(c.get("role"), c.get("user").isPlatformAdmin, "backup.manage");
      const restore = allowed(c.get("role"), c.get("user").isPlatformAdmin, "backup.restore");
      // Why "Back up now" would be refused, as the code the POST would answer with.
      let blocked: string | null = null;
      if (!target) blocked = "no_target";
      else if (!target.enabled) blocked = "target_disabled";
      else if (target.testOk !== true) blocked = "target_untested";
      else if (d.status !== "ready") blocked = "not_ready";
      else if (d.kind === "redis" && !target.includeRedis) blocked = "redis_not_included";
      else if (open) blocked = "backup_running";
      c.header("cache-control", "no-store");
      return c.json({
        database: { slug: d.slug, kind: d.kind, status: d.status },
        configured: !!target,
        // Backups of this database run on their own only while the target is on and tested.
        scheduled:
          !!target &&
          target.enabled &&
          target.testOk === true &&
          d.status === "ready" &&
          (d.kind === "postgres" || target.includeRedis),
        nextBackupAt:
          target?.enabled && target.testOk === true
            ? nextBackupAt(d.id, new Date()).toISOString()
            : null,
        actions: { backupNow: manage && blocked === null, restore },
        backupNowBlocked: manage ? blocked : null,
        backups: rows.map((b) => presentBackup(b, target?.fingerprint ?? null, restore)),
      });
    },
  )
  // Every backup of the project, with whether its database still exists: the
  // Backups page lists the ones whose database is gone, which can still be
  // restored into a new scratch database.
  .get(
    "/projects/:slug/backups",
    requireCan("backup.view"),
    input("param", projectParam),
    async (c) => {
      const project = c.get("project");
      const target = await targetState(db(), project.id);
      const rows = await db()
        .select({
          ...backupColumns,
          databaseExists: sql<boolean>`EXISTS (SELECT 1 FROM ${databases} WHERE ${databases.id} = ${backups.databaseId})`,
        })
        .from(backups)
        .where(eq(backups.projectId, project.id))
        .orderBy(desc(backups.createdAt), desc(backups.id))
        .limit(LIST_MAX);
      const restore = allowed(c.get("role"), c.get("user").isPlatformAdmin, "backup.restore");
      c.header("cache-control", "no-store");
      return c.json({
        restore,
        backups: rows.map((b) => ({
          ...presentBackup(b, target?.fingerprint ?? null, restore),
          databaseExists: b.databaseExists,
        })),
      });
    },
  )
  // Restore a backup into a NEW scratch database. The private key was pasted in the
  // browser and sealed there to the agent's key: the panel stores the sealed bytes in
  // restore_requests.sealed_input, cannot open them, never logs them and never returns
  // them. The agent nulls the column the moment it opens it. Restoring over the live
  // database ("same") is not supported and is refused with a fixed code.
  .post(
    "/projects/:slug/backups/restore",
    requireCan("backup.restore"),
    limit("restore", "project"),
    tooBigRestore,
    input("param", projectParam),
    input("json", restoreInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");
      if (body.target !== "scratch") throw new ApiError(400, "same_not_available");
      if (body.confirm !== RESTORE_WORD) throw new ApiError(400, "confirmation_mismatch");
      const sealed = restoreSealedBytes(body.key.sealed);
      if (!sealed) throw new ApiError(400, "invalid_key");
      const agent = await currentAgentKey();
      if (!agent) throw new ApiError(503, "agent_key_missing");
      if (body.key.keyId !== agent.keyId) throw new ApiError(409, "key_changed");

      const restoreId = await db().transaction(async (tx) => {
        const [b] = await tx
          .select({
            id: backups.id,
            status: backups.status,
            kind: backups.databaseKind,
            slug: backups.databaseSlug,
          })
          .from(backups)
          .where(and(eq(backups.id, body.backupId), eq(backups.projectId, project.id)))
          .for("share");
        if (!b) throw new ApiError(404, "not_found");
        if (b.kind !== "postgres") throw new ApiError(409, "redis_not_supported");
        if (b.status !== "done") throw new ApiError(409, "not_restorable");
        const [t] = await tx
          .select({ projectId: projectBackupTargets.projectId })
          .from(projectBackupTargets)
          .where(eq(projectBackupTargets.projectId, project.id));
        if (!t) throw new ApiError(409, "no_target");
        // One restore at a time per project (the agent runs one at a time anyway).
        const open = await tx
          .select({ id: restoreRequests.id })
          .from(restoreRequests)
          .where(
            and(
              eq(restoreRequests.projectId, project.id),
              inArray(restoreRequests.status, ["queued", "running"]),
            ),
          )
          .limit(1);
        if (open.length > 0) throw new ApiError(409, "restore_running");
        // The scratch database counts toward the project's limit (the agent's insert is
        // refused by the same trigger): say so now, before the key is stored.
        const [n] = await tx
          .select({ n: sql<number>`count(*)::int` })
          .from(databases)
          .where(eq(databases.projectId, project.id));
        if ((n?.n ?? 0) >= PROJECT_DATABASE_LIMIT) throw new ApiError(409, "database_limit");
        const [r] = await tx
          .insert(restoreRequests)
          .values({
            projectId: project.id,
            backupId: b.id,
            target: "scratch",
            userId: user.id,
            sealedInput: sealed,
            keyId: agent.keyId,
          })
          .returning({ id: restoreRequests.id });
        if (!r) throw new ApiError(503, "unavailable");
        const payload: BackupRestorePayload = { restore_id: r.id };
        await tx.insert(jobs).values({
          type: "backup_restore",
          payload,
          projectId: project.id,
          requestedBy: user.id,
        });
        // Ids and the target kind only: never the key.
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "backup.restore_requested",
          target: b.slug,
          metadata: { restoreId: r.id, backupId: b.id, target: "scratch" },
        });
        return r.id;
      });
      return c.json({ ok: true as const, restoreId }, 202);
    },
  )
  // Progress of one restore: queued, verifying (the key and the file are being
  // checked), applying (the scratch database exists and is being filled), done or
  // failed with a fixed code. Selects named columns: never the sealed key.
  .get(
    "/projects/:slug/restores/:id",
    requireCan("backup.view"),
    input("param", projectParam.extend({ id: z.string().uuid() })),
    async (c) => {
      const project = c.get("project");
      const { id } = c.req.valid("param");
      const [r] = await db()
        .select({
          id: restoreRequests.id,
          backupId: restoreRequests.backupId,
          status: restoreRequests.status,
          errorCode: restoreRequests.errorCode,
          targetDatabaseId: restoreRequests.targetDatabaseId,
          attempt: restoreRequests.attempt,
          scratchRemoved: restoreRequests.scratchRemoved,
          createdAt: restoreRequests.createdAt,
          finishedAt: restoreRequests.finishedAt,
        })
        .from(restoreRequests)
        .where(and(eq(restoreRequests.id, id), eq(restoreRequests.projectId, project.id)));
      if (!r) throw new ApiError(404, "not_found");
      let database: { slug: string; status: string } | null = null;
      if (r.targetDatabaseId) {
        const [d] = await db()
          .select({ slug: databases.slug, status: databases.status })
          .from(databases)
          .where(and(eq(databases.id, r.targetDatabaseId), eq(databases.projectId, project.id)));
        database = d ?? null;
      }
      // Attempt 0 is the verifying pass. From attempt 1 on, a scratch database is made
      // (preparing) and filled (applying); a failed attempt removes its empty
      // database and the next one starts again (preparing, attempt + 1).
      const phase =
        r.status === "running"
          ? r.attempt === 0
            ? "verifying"
            : r.targetDatabaseId
              ? "applying"
              : "preparing"
          : r.status;
      c.header("cache-control", "no-store");
      return c.json({
        id: r.id,
        backupId: r.backupId,
        status: r.status,
        phase: phase as "queued" | "verifying" | "preparing" | "applying" | "done" | "failed",
        errorCode: r.errorCode,
        // Which try this is (0 while verifying) out of how many the agent makes.
        attempt: r.attempt,
        maxAttempts: RestoreMaxAttempts,
        // The scratch database, while one exists. A failed attempt removes its empty
        // database (scratchRemoved); only if that removal itself failed is it still here.
        database,
        scratchRemoved: r.scratchRemoved,
        createdAt: r.createdAt.toISOString(),
        finishedAt: r.finishedAt ? r.finishedAt.toISOString() : null,
      });
    },
  );
