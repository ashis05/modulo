import { zValidator } from "@hono/zod-validator";
import { and, eq, gt, inArray, sql } from "drizzle-orm";
import { type Context, Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { createMiddleware } from "hono/factory";
import { HTTPException } from "hono/http-exception";
import { z } from "zod";
import {
  CrateDeleteBatch,
  CrateMaxKeyBytes,
  CrateMaxParts,
  CratePageSize,
  CratePartSize,
  CratePartURLBatch,
  type CrateRequestInput,
  type CrateRequestPayload,
  type CrateResultBody,
  CrateSingleUploadMax,
} from "../../shared/contracts";
import { audit } from "../audit";
import { buckets, crateRequests, crateResults, db, jobs } from "../db";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { allowed, MIN_ROLE } from "../permissions";
import { limit } from "../ratelimit";
import { ApiError } from "../rules";
import { seal } from "../seal";
import { crateSlug } from "./crates";
import { crateHub } from "./db-hub";
import { dropResultKey, heldKeyCount, MAX_KEYS, newResultKey, openResult } from "./dbresult";

// The crate file browser API. It mirrors db-browser.ts. The request is
// sealed to the agent's key, the answer comes back sealed to a per-request key that only
// this process holds (dbresult.ts), and a result is handed to the requester exactly once.
//
// No object bytes ever pass through the panel: an upload or a download is a presigned URL
// (5 minutes, one object, one verb) that the agent mints and seals into the answer, and
// the browser then talks to s3.<domain> itself. Nothing here stores or logs object keys
// outside the audit row, presigned URLs, or Garage's error text; every error body is a
// fixed code.

const bytes = (max: number) => (s: string) => Buffer.byteLength(s) <= max;
// No control characters (C0, DEL, C1).
const noControl = (s: string) => {
  for (let i = 0; i < s.length; i++) {
    const n = s.charCodeAt(i);
    if (n <= 0x1f || (n >= 0x7f && n <= 0x9f)) return false;
  }
  return true;
};

// An object key: the agent rejects the same (bad_key), this only saves a round trip.
const objectKey = z
  .string()
  .min(1)
  .refine(bytes(CrateMaxKeyBytes), "Too long")
  .refine(noControl, "Bad key")
  .refine((s) => !s.startsWith("/"), "Bad key");
// A folder being listed or searched: "" is the root.
const prefix = z
  .string()
  .refine(bytes(CrateMaxKeyBytes), "Too long")
  .refine(noControl, "Bad key")
  .refine((s) => !s.startsWith("/"), "Bad key");
const folderName = z
  .string()
  .min(1)
  .max(255)
  .refine(bytes(255), "Too long")
  .refine(noControl, "Bad key")
  .refine((s) => !s.includes("/"), "Bad key");
const cursor = z.string().max(2048);
const pageSize = z.number().int().min(1).max(CratePageSize);
const uploadId = z.string().min(1).max(512);
// A content type only labels the object; the agent and the preview allowlist decide what runs.
const contentType = z
  .string()
  .min(1)
  .max(255)
  .refine((s) => [...s].every((ch) => ch >= " " && ch <= "~"), "Bad type");

const crateParam = z.object({ slug: z.string(), crate: crateSlug });
const reqParam = crateParam.extend({ id: z.uuid() });

// The biggest object a multipart upload can carry.
const MAX_OBJECT_BYTES = CrateMaxParts * CratePartSize;

export const readInput = z.discriminatedUnion("op", [
  z.object({
    op: z.literal("list"),
    prefix: prefix.optional(),
    cursor: cursor.optional(),
    pageSize: pageSize.optional(),
  }),
  z.object({ op: z.literal("head"), key: objectKey }),
  // A key prefix, no full text.
  z.object({
    op: z.literal("search"),
    query: z
      .string()
      .min(1)
      .refine(bytes(CrateMaxKeyBytes), "Too long")
      .refine(noControl, "Bad key"),
    cursor: cursor.optional(),
    pageSize: pageSize.optional(),
  }),
  z.object({ op: z.literal("download"), key: objectKey }),
  z.object({ op: z.literal("preview"), key: objectKey }),
]);

const completedPart = z.object({
  number: z.number().int().min(1).max(CrateMaxParts),
  etag: z
    .string()
    .min(1)
    .max(200)
    .regex(/^[A-Za-z0-9"_-]+$/),
});

export const writeInput = z.discriminatedUnion("op", [
  // The parent folder is `prefix`; the new folder's name is `key` (no slash in it).
  z.object({ op: z.literal("mkdir"), prefix: prefix.optional(), key: folderName }),
  // One or more keys; or every object under a folder, with the typed count when it holds more
  // than one object (the agent counts first and answers needs_confirm with the number).
  z
    .object({
      op: z.literal("delete"),
      keys: z.array(objectKey).min(1).max(CrateDeleteBatch).optional(),
      deletePrefix: z.boolean().optional(),
      prefix: prefix.optional(),
      confirm: z.number().int().min(0).max(100000).optional(),
    })
    .refine((b) => (b.deletePrefix ? !!b.prefix && b.prefix.endsWith("/") && !b.keys : !!b.keys), {
      message: "Either keys, or deletePrefix with a folder",
    }),
  // One presigned PUT, for an object up to 16 MiB.
  z.object({
    op: z.literal("upload"),
    key: objectKey,
    contentType: contentType.optional(),
    size: z.number().int().min(0).max(CrateSingleUploadMax),
  }),
  z.object({
    op: z.literal("upload_begin"),
    key: objectKey,
    contentType: contentType.optional(),
    size: z.number().int().min(1).max(MAX_OBJECT_BYTES),
  }),
  z.object({
    op: z.literal("upload_part"),
    key: objectKey,
    uploadId,
    parts: z.array(z.number().int().min(1).max(CrateMaxParts)).min(1).max(CratePartURLBatch),
  }),
  z.object({
    op: z.literal("upload_complete"),
    key: objectKey,
    uploadId,
    done: z.array(completedPart).min(1).max(CrateMaxParts),
  }),
  z.object({ op: z.literal("upload_abort"), key: objectKey, uploadId }),
]);

type ReadBody = z.infer<typeof readInput>;
type WriteBody = z.infer<typeof writeInput>;
type Body = ReadBody | WriteBody;
type Ctx = Context<Env>;

// ---- fixed-string validation and errors ---------------------------------------

// Like input("json") but the body only says which field was wrong, never why or with what
// value (an object key can be a file name).
const bodyInput = <T extends z.ZodType>(schema: T) =>
  zValidator("json", schema, (result, c) => {
    if (!result.success) {
      return c.json(
        {
          error: "bad_request" as const,
          issues: result.error.issues.map((i) => ({
            path: i.path
              .filter((p) => typeof p === "number" || /^[a-zA-Z_]+$/.test(String(p)))
              .join("."),
          })),
        },
        400,
      );
    }
  });

// Malformed JSON would make zValidator throw an HTTPException; answer it here.
const parseJson = createMiddleware<Env>(async (c, next) => {
  try {
    await c.req.json();
  } catch {
    return c.json({ error: "bad_request" as const, issues: [] }, 400);
  }
  return next();
});

export const noStore = createMiddleware<Env>(async (c, next) => {
  c.header("Cache-Control", "no-store");
  return next();
});

// upload_complete for 10,000 parts is about 600 KB of JSON.
const tooBig = bodyLimit({
  maxSize: 1024 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// ---- helpers --------------------------------------------------------------------

export const MAX_OPEN_PER_USER = 2;
export const STALE_OPEN_MINUTES = 10; // a queued row older than this no longer counts
// How long a POST holds the connection for the answer before returning 202.
// An object so tests can shorten it.
export const browserTuning = { waitMs: 20_000 };

// What each op needs. List, head, search, download and preview are crate.browse; mkdir
// and the upload steps are crate.upload; delete is crate.delete_object. A viewer can see
// a crate (crate.view) but none of this.
const ACTION_OF = {
  list: "crate.browse",
  head: "crate.browse",
  search: "crate.browse",
  download: "crate.browse",
  preview: "crate.browse",
  mkdir: "crate.upload",
  upload: "crate.upload",
  upload_begin: "crate.upload",
  upload_part: "crate.upload",
  upload_complete: "crate.upload",
  upload_abort: "crate.upload",
  delete: "crate.delete_object",
} as const satisfies Record<Body["op"], keyof typeof MIN_ROLE>;

const AUDIT_ACTION: Partial<Record<Body["op"], string>> = {
  download: "crate.download",
  preview: "crate.preview",
  mkdir: "crate.mkdir",
  delete: "crate.delete_objects",
  upload: "crate.upload_start",
  upload_begin: "crate.upload_start",
  upload_complete: "crate.upload",
  upload_abort: "crate.upload_abort",
};

export function toInput(b: Body, resultKey: string): CrateRequestInput {
  const base = { op: b.op, result_key: resultKey };
  switch (b.op) {
    case "list":
      return { ...base, prefix: b.prefix, cursor: b.cursor, page_size: b.pageSize };
    case "head":
    case "download":
    case "preview":
      return { ...base, key: b.key };
    case "search":
      return { ...base, query: b.query, cursor: b.cursor, page_size: b.pageSize };
    case "mkdir":
      return { ...base, prefix: b.prefix, key: b.key };
    case "delete":
      return b.deletePrefix
        ? { ...base, prefix: b.prefix, delete_prefix: true, confirm: b.confirm }
        : { ...base, keys: b.keys };
    case "upload":
    case "upload_begin":
      return { ...base, key: b.key, content_type: b.contentType, size: b.size };
    case "upload_part":
      return { ...base, key: b.key, upload_id: b.uploadId, parts: b.parts };
    case "upload_complete":
      return { ...base, key: b.key, upload_id: b.uploadId, done: b.done };
    case "upload_abort":
      return { ...base, key: b.key, upload_id: b.uploadId };
  }
}

// Audit metadata: the op, counts and sizes, and the key or folder the person chose (shown
// in the log, never used in a query). Never a presigned URL, upload id or etag.
function auditMeta(b: Body, crateId: string) {
  const meta: Record<string, unknown> = { crateId, op: b.op };
  if ("key" in b && b.op !== "mkdir") meta.key = b.key;
  if (b.op === "mkdir") meta.folder = `${b.prefix ?? ""}${b.key}/`;
  if (b.op === "delete") {
    if (b.deletePrefix) meta.prefix = b.prefix;
    meta.count = b.deletePrefix ? (b.confirm ?? null) : (b.keys?.length ?? 0);
    if (!b.deletePrefix && b.keys && b.keys.length <= 20) meta.keys = b.keys;
  }
  if (b.op === "upload" || b.op === "upload_begin") meta.size = b.size;
  if (b.op === "upload_complete") meta.parts = b.done.length;
  return meta;
}

// ---- reading a request's state --------------------------------------------------

export type Delivery =
  | { kind: "done"; body: CrateResultBody; op: string }
  | { kind: "failed"; code: string; count?: number }
  | { kind: "pending"; status: "queued" | "running" }
  | { kind: "gone" };

const CODE_RE = /^[a-z_]{3,24}$/;

// The one place a result leaves the database: delete-returning, only for the
// requester, only before expiry. Then it is opened with the in-memory key.
export async function take(
  requestId: string,
  userId: string,
  crateId: string,
  projectId: string,
): Promise<Delivery> {
  const [r] = await db()
    .select({
      status: crateRequests.status,
      errorCode: crateRequests.errorCode,
      op: crateRequests.op,
    })
    .from(crateRequests)
    .where(
      and(
        eq(crateRequests.id, requestId),
        eq(crateRequests.userId, userId),
        eq(crateRequests.bucketId, crateId),
        eq(crateRequests.projectId, projectId),
      ),
    );
  if (!r) return { kind: "gone" };

  const got = await db()
    .delete(crateResults)
    .where(
      and(
        eq(crateResults.requestId, requestId),
        gt(crateResults.expiresAt, sql`now()`),
        sql`exists (select 1 from crate_requests r where r.id = ${requestId} and r.user_id = ${userId})`,
      ),
    )
    .returning({ sealedBody: crateResults.sealedBody });
  const row = got[0];
  if (row) {
    const opened = await openResult<CrateResultBody>(requestId, userId, row.sealedBody);
    if (opened.kind === "ok") {
      // An answer that carries an error code is a refusal, not a result.
      const code = opened.body.error_code;
      if (code) {
        const safe = CODE_RE.test(code) ? code : "failed";
        // A folder delete answers needs_confirm with how many objects it would remove; the
        // person types that number back. It is a count, never a key name.
        const n = opened.body.count;
        if (safe === "needs_confirm" && Number.isInteger(n) && (n as number) >= 0) {
          return { kind: "failed", code: safe, count: n as number };
        }
        return { kind: "failed", code: safe };
      }
      return { kind: "done", body: opened.body, op: r.op };
    }
    if (opened.kind === "too_large") return { kind: "failed", code: "too_large" };
    return { kind: "gone" }; // lost key (restart) or unreadable: run it again
  }

  if (r.status === "queued" || r.status === "running") return { kind: "pending", status: r.status };
  // Over: nothing to deliver. Tidy a leftover (expired) result and the key.
  dropResultKey(requestId);
  await db().delete(crateResults).where(eq(crateResults.requestId, requestId));
  if (r.status === "done") return { kind: "gone" }; // delivered already, or expired
  const code = r.errorCode && CODE_RE.test(r.errorCode) ? r.errorCode : r.status;
  return { kind: "failed", code };
}

// A delete and a finished upload write the audit row from the result, once (the result is
// delivered only once), because only the answer knows the count and the bytes.
async function auditResult(
  c: Ctx,
  d: Extract<Delivery, { kind: "done" }>,
  crate: { id: string; slug: string },
) {
  if (d.op !== "delete" && d.op !== "upload_complete") return;
  await audit(db(), {
    actorId: c.get("user").id,
    projectId: c.get("project").id,
    action: d.op === "delete" ? "crate.deleted_objects" : "crate.uploaded",
    target: crate.slug,
    metadata: {
      crateId: crate.id,
      op: d.op,
      count: d.body.count ?? null,
      bytes: d.body.bytes ?? null,
    },
  });
}

async function respond(c: Ctx, id: string, d: Delivery, crate: { id: string; slug: string }) {
  switch (d.kind) {
    case "done":
      await auditResult(c, d, crate).catch(() => {});
      // 200 is the result itself (a CrateResultBody).
      return c.json(d.body, 200);
    case "failed":
      // The request ended without an answer: a fixed code, never a message.
      return c.json(
        d.count === undefined ? { error: d.code } : { error: d.code, count: d.count },
        422,
      );
    case "pending":
      return c.json({ id, status: d.status }, 202);
    case "gone":
      return c.json({ error: "not_found" as const }, 404);
  }
}

// ---- the routes ------------------------------------------------------------------

async function crateOf(c: Ctx) {
  const [row] = await db()
    .select({ id: buckets.id, slug: buckets.slug, status: buckets.status })
    .from(buckets)
    .where(
      and(eq(buckets.projectId, c.get("project").id), eq(buckets.slug, c.req.param("crate") ?? "")),
    );
  return row ?? null;
}

async function submit(c: Ctx, b: Body, mode: "read" | "write") {
  const user = c.get("user");
  const project = c.get("project");

  // A route-level can() has run; the op itself may need a stronger action (delete).
  const need = ACTION_OF[b.op];
  if (!allowed(c.get("role"), user.isPlatformAdmin, need)) {
    return c.json({ error: "forbidden" as const, needs: MIN_ROLE[need] }, 403);
  }

  const cr = await crateOf(c);
  if (!cr) return c.json({ error: "not_found" as const }, 404);
  if (cr.status !== "ready") return c.json({ error: "not_ready" as const }, 409);
  if (heldKeyCount() >= MAX_KEYS) return c.json({ error: "busy" as const }, 503);

  const key = await newResultKey();
  let sealed: Awaited<ReturnType<typeof seal>>;
  try {
    sealed = await seal(JSON.stringify(toInput(b, key.resultKey)));
  } catch (e) {
    key.discard();
    if (e instanceof ApiError) return c.json({ error: "not_configured" as const }, 503);
    throw e;
  }

  let created: { id: string } | "too_many";
  let heldId: string | undefined;
  try {
    created = await db().transaction(async (tx) => {
      // Serialise this user's submissions so the cap cannot be raced past.
      await tx.execute(
        sql`select pg_advisory_xact_lock(hashtextextended(${`cratereq:${user.id}`}, 0))`,
      );
      const [open] = await tx
        .select({ n: sql<number>`count(*)::int` })
        .from(crateRequests)
        .where(
          and(
            eq(crateRequests.userId, user.id),
            inArray(crateRequests.status, ["queued", "running"]),
            sql`${crateRequests.createdAt} > now() - make_interval(mins => ${STALE_OPEN_MINUTES})`,
          ),
        );
      if ((open?.n ?? 0) >= MAX_OPEN_PER_USER) return "too_many" as const;
      const [row] = await tx
        .insert(crateRequests)
        .values({
          projectId: project.id,
          bucketId: cr.id,
          userId: user.id,
          op: b.op,
          mode,
          sealedInput: Buffer.from(sealed.sealed),
          keyId: sealed.keyId,
        })
        .returning({ id: crateRequests.id });
      if (!row) throw new Error("insert");
      // Hold the result key BEFORE the job exists: without it nobody could ever open the
      // answer, and a write would run with its result already lost. Failing here rolls
      // the transaction back, so no job is queued.
      if (!key.hold(row.id, user.id)) throw new ApiError(503, "busy");
      heldId = row.id;
      const payload: CrateRequestPayload = { request_id: row.id };
      await tx.insert(jobs).values({
        type: mode === "write" ? "crate_write" : "crate_read",
        payload,
        projectId: project.id,
        requestedBy: user.id,
      });
      const act = AUDIT_ACTION[b.op];
      if (act) {
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: act,
          target: cr.slug,
          metadata: auditMeta(b, cr.id),
        });
      }
      return row;
    });
  } catch (e) {
    // Nothing was stored (the transaction rolled back): forget the key.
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
  await crateHub.waitFor(
    id,
    browserTuning.waitMs,
    async () => {
      last = await take(id, user.id, cr.id, project.id);
      return last.kind !== "pending";
    },
    signal,
  );
  // The client went away while we waited (it cannot know the id yet): stop the work and
  // free the user's slot.
  if (signal.aborted && last.kind === "pending") {
    await cancelMine(id, user.id, cr.id, project.id).catch(() => {});
  }
  return respond(c, id, last, cr);
}

// Cancels the requester's own request. Queued: never runs (and its job is cancelled).
// Running: the agent is asked to stop. Either way the result key and any stored result
// are dropped. null: not theirs.
export async function cancelMine(id: string, userId: string, crateId: string, projectId: string) {
  const mine = and(
    eq(crateRequests.id, id),
    eq(crateRequests.userId, userId),
    eq(crateRequests.bucketId, crateId),
    eq(crateRequests.projectId, projectId),
  );
  const out = await db().transaction(async (tx) => {
    const [r] = await tx
      .select({ status: crateRequests.status })
      .from(crateRequests)
      .where(mine)
      .for("update");
    if (!r) return null;
    if (r.status === "queued") {
      await tx
        .update(crateRequests)
        .set({
          status: "cancelled",
          cancelRequested: true,
          finishedAt: new Date(),
          sealedInput: null,
        })
        .where(mine);
      await tx
        .update(jobs)
        .set({ status: "cancelled", finishedAt: new Date() })
        .where(and(sql`${jobs.payload}->>'request_id' = ${id}`, eq(jobs.status, "queued")));
      return "cancelled";
    }
    if (r.status === "running") {
      await tx.update(crateRequests).set({ cancelRequested: true }).where(mine);
      return "cancelling";
    }
    return r.status;
  });
  if (!out) return null;
  // Whatever happens next, the user asked not to see it.
  dropResultKey(id);
  await db().delete(crateResults).where(eq(crateResults.requestId, id));
  return out;
}

const BROWSE = "/projects/:slug/crates/:crate/browse";

export const crateBrowserRoutes = new Hono<Env>()
  .use(`${BROWSE}/*`, noStore)
  .post(
    `${BROWSE}/read`,
    requireCan("crate.browse"),
    limit("cratebrowse", "user"),
    tooBig,
    input("param", crateParam),
    parseJson,
    bodyInput(readInput),
    (c) => submit(c, c.req.valid("json"), "read"),
  )
  // The route needs crate.upload (the lowest write action); a delete is checked again in
  // submit() against crate.delete_object.
  .post(
    `${BROWSE}/write`,
    requireCan("crate.upload"),
    limit("cratebrowse", "user"),
    tooBig,
    input("param", crateParam),
    parseJson,
    bodyInput(writeInput),
    (c) => submit(c, c.req.valid("json"), "write"),
  )
  // Polling for a request the POST answered 202 for. A write's result is polled with the
  // same action as the route that made it: crate.browse also covers writes of people who
  // can write, because upload and delete are developer actions as well. Whoever polls must
  // still be the requester (take() checks).
  .get(
    `${BROWSE}/requests/:id`,
    requireCan("crate.browse"),
    input("param", reqParam),
    async (c) => {
      const cr = await crateOf(c);
      if (!cr) return c.json({ error: "not_found" as const }, 404);
      const id = c.req.valid("param").id;
      return respond(c, id, await take(id, c.get("user").id, cr.id, c.get("project").id), cr);
    },
  )
  .post(
    `${BROWSE}/requests/:id/cancel`,
    requireCan("crate.browse"),
    input("param", reqParam),
    async (c) => {
      const cr = await crateOf(c);
      if (!cr) return c.json({ error: "not_found" as const }, 404);
      const id = c.req.valid("param").id;
      const out = await cancelMine(id, c.get("user").id, cr.id, c.get("project").id);
      if (!out) return c.json({ error: "not_found" as const }, 404);
      return c.json({ id, status: out }, out === "cancelling" ? 202 : 200);
    },
  )
  // Every error from this group is a fixed code: no message, stack or SQL from the driver.
  .onError((err, c) => {
    c.header("Cache-Control", "no-store");
    if (err instanceof ApiError) return c.json({ error: err.code, ...err.extra }, err.status);
    if (err instanceof HTTPException) {
      return err.status === 413
        ? c.json({ error: "too_large" as const }, 413)
        : c.json({ error: "bad_request" as const }, 400);
    }
    console.error("crate-browser: internal error", err instanceof Error ? err.name : "unknown");
    return c.json({ error: "internal" as const }, 500);
  });
