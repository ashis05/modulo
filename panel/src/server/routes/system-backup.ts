import { and, desc, eq, gt, inArray, sql } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import type { SystemBackupPayload } from "../../shared/contracts";
import { isAgeRecipient, recipientFingerprint } from "../agerecipient";
import { audit } from "../audit";
import { db, jobs, systemBackupSettings, systemBackups, type Tx } from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requirePlatformAdmin } from "../middleware";
import { limit } from "../ratelimit";
import { ApiError } from "../rules";
import { currentAgentKey } from "./agentkey";
import { normaliseEndpoint, normalisePrefix, sealedBytes, validBucket } from "./backups";

// Backup of Modulo's own state: its database, the agent's keys
// and the route files, to the platform admin's bucket, encrypted to two age keys.
//
// The same rules as routes/backups.ts, and one more owner:
// - Platform admins only (requirePlatformAdmin first, then the rate limit, then
//   zod). These are platform settings, not project actions, like routes/platform.ts.
// - The S3 credentials are sealed IN THE BROWSER to the agent's key. No route
//   returns them, sealed or not: every select names its columns and the response
//   types have no field for them. The age private keys never reach the server.
// - The panel never talks to the bucket or to Docker. "Test" and "Run now" only
//   insert a job, with the requesting user, so the agent re-checks that the person
//   is still a platform admin.
// - No audit row, log line or error carries a credential, a key or a bucket name:
//   audits name the fields that changed, never their values.

const TEST_JOB = "system_backup_test";
const RUN_JOB = "system_backup_run";
// How many of the newest objects the page lists.
const LIST_LIMIT = 30;
// A "running" row older than this is a run the agent lost (it dies with the agent;
// the next run closes it), so it must not block "Run now" for ever. A run holds at
// most three objects of two hours each.
const STALE_RUNNING_MS = 7 * 3600_000;

export type SystemBackupTestState = {
  // null: not tested since the settings last changed. Scheduled backups wait for true.
  ok: boolean | null;
  testedAt: string | null;
  errorCode: string | null;
};

export type SystemBackupItem = {
  id: string;
  kind: "db" | "keys" | "routes";
  scheduleKind: "daily" | "weekly" | "manual";
  status: "running" | "done" | "failed" | "pruned";
  objectKey: string | null;
  sizeBytes: number | null;
  recipientFingerprint: string | null;
  errorCode: string | null;
  createdAt: string;
  finishedAt: string | null;
};

export type SystemBackupView =
  | { configured: false }
  | {
      configured: true;
      enabled: boolean;
      endpoint: string;
      bucket: string;
      prefix: string;
      // The PUBLIC keys (age1...), so the form can save other settings without asking again.
      ageRecipientDb: string;
      ageRecipientKeys: string;
      fingerprintDb: string;
      fingerprintKeys: string;
      // True when one key protects both objects: the page warns.
      sameKey: boolean;
      hasCredentials: true;
      test: SystemBackupTestState;
      // A test or a run is queued or running.
      testing: boolean;
      running: boolean;
      updatedAt: string;
      backups: SystemBackupItem[];
    };

const credentialsInput = z.object({
  // base64 of a sealed box made in the browser.
  sealed: z.string().min(1).max(4096),
  keyId: z.string().min(1).max(64),
});

export const systemSettingsInput = z.object({
  endpoint: z.string().max(300),
  bucket: z.string().max(80),
  prefix: z.string().max(130).optional(),
  enabled: z.boolean().default(true),
  // Encrypts the database dump and the route files.
  ageRecipientDb: z.string().max(100),
  // Encrypts the key bundle. May equal the first (the page warns).
  ageRecipientKeys: z.string().max(100),
  // Required for new settings and whenever the endpoint changes; otherwise the saved ones stay.
  credentials: credentialsInput.optional(),
});

const tooBig = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

type Q = Tx | ReturnType<typeof db>;

// Explicit columns: sealed_credentials and key_id are never selected by a read route.
const columns = {
  endpoint: systemBackupSettings.endpoint,
  bucket: systemBackupSettings.bucket,
  prefix: systemBackupSettings.prefix,
  enabled: systemBackupSettings.enabled,
  ageRecipientDb: systemBackupSettings.ageRecipientDb,
  ageRecipientKeys: systemBackupSettings.ageRecipientKeys,
  fingerprintDb: systemBackupSettings.fingerprintDb,
  fingerprintKeys: systemBackupSettings.fingerprintKeys,
  testedAt: systemBackupSettings.testedAt,
  testOk: systemBackupSettings.testOk,
  testErrorCode: systemBackupSettings.testErrorCode,
  updatedAt: systemBackupSettings.updatedAt,
};

async function openJob(q: Q, type: string): Promise<boolean> {
  const rows = await q
    .select({ id: jobs.id })
    .from(jobs)
    .where(and(eq(jobs.type, type), inArray(jobs.status, ["queued", "running"])))
    .limit(1);
  return rows.length > 0;
}

async function present(q: Q): Promise<SystemBackupView> {
  const [r] = await q
    .select(columns)
    .from(systemBackupSettings)
    .where(eq(systemBackupSettings.id, 1));
  if (!r) return { configured: false };
  const list = await q
    .select({
      id: systemBackups.id,
      kind: systemBackups.kind,
      scheduleKind: systemBackups.scheduleKind,
      status: systemBackups.status,
      objectKey: systemBackups.objectKey,
      sizeBytes: systemBackups.sizeBytes,
      recipientFingerprint: systemBackups.recipientFingerprint,
      errorCode: systemBackups.errorCode,
      createdAt: systemBackups.createdAt,
      finishedAt: systemBackups.finishedAt,
    })
    .from(systemBackups)
    .orderBy(desc(systemBackups.createdAt), desc(systemBackups.id))
    .limit(LIST_LIMIT);
  const testing = await openJob(q, TEST_JOB);
  const cutoff = Date.now() - STALE_RUNNING_MS;
  const running =
    (await openJob(q, RUN_JOB)) ||
    list.some((b) => b.status === "running" && b.createdAt.getTime() > cutoff);
  return {
    configured: true,
    enabled: r.enabled,
    endpoint: r.endpoint,
    bucket: r.bucket,
    prefix: r.prefix,
    ageRecipientDb: r.ageRecipientDb,
    ageRecipientKeys: r.ageRecipientKeys,
    fingerprintDb: r.fingerprintDb,
    fingerprintKeys: r.fingerprintKeys,
    sameKey: r.ageRecipientDb === r.ageRecipientKeys,
    hasCredentials: true,
    test: {
      ok: r.testOk,
      testedAt: r.testedAt ? r.testedAt.toISOString() : null,
      errorCode: r.testErrorCode,
    },
    testing,
    running,
    updatedAt: r.updatedAt.toISOString(),
    backups: list.map((b) => ({
      id: b.id,
      kind: b.kind as SystemBackupItem["kind"],
      scheduleKind: b.scheduleKind as SystemBackupItem["scheduleKind"],
      status: b.status as SystemBackupItem["status"],
      objectKey: b.objectKey,
      sizeBytes: b.sizeBytes,
      recipientFingerprint: b.recipientFingerprint,
      errorCode: b.errorCode,
      createdAt: b.createdAt.toISOString(),
      finishedAt: b.finishedAt ? b.finishedAt.toISOString() : null,
    })),
  };
}

export const systemBackupRoutes = new Hono<Env>()
  .get("/admin/system-backup", requirePlatformAdmin(), async (c) => {
    c.header("cache-control", "no-store");
    return c.json(await present(db()));
  })
  .put(
    "/admin/system-backup",
    requirePlatformAdmin(),
    limit("backup-write", "user"),
    tooBig,
    input("json", systemSettingsInput),
    async (c) => {
      const user = c.get("user");
      const body = c.req.valid("json");

      const endpoint = normaliseEndpoint(body.endpoint);
      if (!endpoint) throw new ApiError(400, "invalid_endpoint");
      if (!validBucket(body.bucket)) throw new ApiError(400, "invalid_bucket");
      const prefix = normalisePrefix(body.prefix);
      if (!prefix) throw new ApiError(400, "invalid_prefix");
      const recipDb = body.ageRecipientDb.trim();
      const recipKeys = body.ageRecipientKeys.trim();
      if (!isAgeRecipient(recipDb)) throw new ApiError(400, "invalid_recipient");
      if (!isAgeRecipient(recipKeys)) throw new ApiError(400, "invalid_recipient");

      let creds: { sealed: Buffer; keyId: string } | null = null;
      if (body.credentials) {
        const sealed = sealedBytes(body.credentials.sealed);
        if (!sealed) throw new ApiError(400, "invalid_credentials");
        const key = await currentAgentKey();
        if (!key) throw new ApiError(503, "agent_key_missing");
        if (body.credentials.keyId !== key.keyId) throw new ApiError(409, "key_changed");
        creds = { sealed, keyId: key.keyId };
      }

      const result = await db().transaction(async (tx) => {
        const [existing] = await tx
          .select({
            endpoint: systemBackupSettings.endpoint,
            bucket: systemBackupSettings.bucket,
            prefix: systemBackupSettings.prefix,
            ageRecipientDb: systemBackupSettings.ageRecipientDb,
            ageRecipientKeys: systemBackupSettings.ageRecipientKeys,
          })
          .from(systemBackupSettings)
          .where(eq(systemBackupSettings.id, 1))
          .for("update");

        // Credentials are needed for new settings, and when the endpoint changes
        // (the saved ones must not be sent to a host the admin never gave them to).
        if (!creds && (!existing || existing.endpoint !== endpoint)) {
          throw new ApiError(400, "credentials_required");
        }

        const changed: string[] = [];
        if (!existing || existing.endpoint !== endpoint) changed.push("endpoint");
        if (!existing || existing.bucket !== body.bucket) changed.push("bucket");
        if (!existing || existing.prefix !== prefix) changed.push("prefix");
        if (!existing || existing.ageRecipientDb !== recipDb) changed.push("recipient_db");
        if (!existing || existing.ageRecipientKeys !== recipKeys) changed.push("recipient_keys");
        if (creds) changed.push("credentials");

        const values = {
          endpoint,
          bucket: body.bucket,
          prefix,
          ageRecipientDb: recipDb,
          ageRecipientKeys: recipKeys,
          fingerprintDb: recipientFingerprint(recipDb),
          fingerprintKeys: recipientFingerprint(recipKeys),
          enabled: body.enabled,
          updatedBy: user.id,
        };
        if (!existing) {
          if (!creds) throw new ApiError(400, "credentials_required");
          try {
            await tx.insert(systemBackupSettings).values({
              id: 1,
              ...values,
              sealedCredentials: creds.sealed,
              keyId: creds.keyId,
            });
          } catch (err) {
            if (isUniqueViolation(err)) throw new ApiError(409, "conflict");
            throw err;
          }
        } else {
          // Anything that could point backups somewhere new, or at the same place with
          // other keys, bumps the revision and clears the test: scheduled backups stop
          // until a new test passes, and a slow test of the old settings cannot mark the
          // new ones as tested (the agent stores a result only for its revision).
          const moves = changed.length > 0;
          await tx
            .update(systemBackupSettings)
            .set({
              ...values,
              updatedAt: new Date(),
              ...(creds ? { sealedCredentials: creds.sealed, keyId: creds.keyId } : {}),
              ...(moves
                ? {
                    configRev: sql`${systemBackupSettings.configRev} + 1`,
                    testedAt: null,
                    testOk: null,
                    testErrorCode: null,
                  }
                : {}),
            })
            .where(eq(systemBackupSettings.id, 1));
        }
        // Names of the fields that changed, never a value.
        await audit(tx, {
          actorId: user.id,
          action: "system_backup.settings_set",
          target: "system",
          metadata: { created: !existing, changed, sameKey: recipDb === recipKeys },
        });
        return present(tx);
      });
      c.header("cache-control", "no-store");
      return c.json(result, 200);
    },
  )
  .post(
    "/admin/system-backup/test",
    requirePlatformAdmin(),
    limit("backup-test", "user"),
    async (c) => {
      const user = c.get("user");
      const queued = await db().transaction(async (tx) => {
        const [t] = await tx
          .select({ id: systemBackupSettings.id })
          .from(systemBackupSettings)
          .where(eq(systemBackupSettings.id, 1))
          .for("update");
        if (!t) throw new ApiError(409, "no_target");
        // One test at a time: the row lock makes the check and the insert one step.
        if (await openJob(tx, TEST_JOB)) return false;
        const payload: SystemBackupPayload = {};
        await tx.insert(jobs).values({ type: TEST_JOB, payload, requestedBy: user.id });
        await audit(tx, {
          actorId: user.id,
          action: "system_backup.test_requested",
          target: "system",
          metadata: {},
        });
        return true;
      });
      return c.json({ ok: true as const, queued }, 202);
    },
  )
  .post(
    "/admin/system-backup/run",
    requirePlatformAdmin(),
    limit("backup-write", "user"),
    async (c) => {
      const user = c.get("user");
      const queued = await db().transaction(async (tx) => {
        const [t] = await tx
          .select({ testOk: systemBackupSettings.testOk })
          .from(systemBackupSettings)
          .where(eq(systemBackupSettings.id, 1))
          .for("update");
        if (!t) throw new ApiError(409, "no_target");
        // A run needs a passed test of the current settings, like the schedule does.
        if (t.testOk !== true) throw new ApiError(409, "untested");
        // One run at a time: the row lock makes the check and the insert one step.
        const open = await tx
          .select({ id: systemBackups.id })
          .from(systemBackups)
          .where(
            and(
              eq(systemBackups.status, "running"),
              gt(systemBackups.createdAt, new Date(Date.now() - STALE_RUNNING_MS)),
            ),
          )
          .limit(1);
        if (open.length > 0 || (await openJob(tx, RUN_JOB))) return false;
        const payload: SystemBackupPayload = {};
        await tx.insert(jobs).values({ type: RUN_JOB, payload, requestedBy: user.id });
        await audit(tx, {
          actorId: user.id,
          action: "system_backup.run_requested",
          target: "system",
          metadata: {},
        });
        return true;
      });
      return c.json({ ok: true as const, queued }, 202);
    },
  );
