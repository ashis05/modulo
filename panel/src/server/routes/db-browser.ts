import { zValidator } from "@hono/zod-validator";
import { and, eq, gt, inArray, sql } from "drizzle-orm";
import { type Context, Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { createMiddleware } from "hono/factory";
import { HTTPException } from "hono/http-exception";
import { z } from "zod";
import type { DbRequestInput, DbResultBody } from "../../shared/contracts";
import { buildBatch, MAX_BATCH_EDITS, type RowEdit, validateEdits } from "../../shared/editSql";
import { classify, splitSql } from "../../shared/sql";
import { audit } from "../audit";
import { databases, db, dbRequests, dbResults, jobs } from "../db";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { limit } from "../ratelimit";
import { ApiError } from "../rules";
import { seal } from "../seal";
import { databaseSlug } from "./databases";
import { dbHub } from "./db-hub";
import { dropResultKey, heldKeyCount, MAX_KEYS, newResultKey, openResult } from "./dbresult";

// The database browser API. The request is sealed to the agent's
// key, the answer comes back sealed to a per-request key that only this process
// holds (dbresult.ts), and a result is handed to the requester exactly once.
// Nothing here ever stores or logs SQL, params, values, rows or database error
// text; every error body is a fixed code.

const bytes = (max: number) => (s: string) => Buffer.byteLength(s) <= max;
const sqlText = z.string().refine(bytes(65536), "Too long");
const param = z.string().refine(bytes(1024), "Too long");

const dbParam = z.object({ slug: z.string(), db: databaseSlug });
const reqParam = dbParam.extend({ id: z.uuid() });

const filter = z.object({
  column: z.string().min(1).max(128),
  op: z.enum([
    "eq",
    "ne",
    "lt",
    "le",
    "gt",
    "ge",
    "contains",
    "starts_with",
    "is_null",
    "not_null",
    "in",
  ]),
  value: z.string().max(1024).optional(),
  values: z.array(z.string().max(1024)).max(20).optional(),
});
const sort = z.object({ column: z.string().min(1).max(128), dir: z.enum(["asc", "desc"]) });
const tableRef = { schema: z.string().min(1).max(128), table: z.string().min(1).max(128) };

export const readInput = z.discriminatedUnion("op", [
  z.object({ op: z.literal("pg.schema") }),
  z.object({
    op: z.literal("pg.rows"),
    ...tableRef,
    filters: z.array(filter).max(10),
    sort: z.array(sort).max(3),
    page: z.number().int().min(0),
    pageSize: z.union([z.literal(25), z.literal(50), z.literal(100), z.literal(200)]),
  }),
  z.object({ op: z.literal("pg.count"), ...tableRef, filters: z.array(filter).max(10) }),
  z.object({
    op: z.literal("pg.query"),
    sql: sqlText,
    params: z.array(param).max(50).optional(),
    maxRows: z.number().int().min(1).max(1000),
  }),
  z.object({
    op: z.literal("redis.scan"),
    pattern: z.string().refine(bytes(256), "Too long"),
    type: z.string().max(32).optional(),
    cursor: z.string().max(64),
    count: z.number().int().min(100).max(1000).optional(),
  }),
  z.object({
    op: z.literal("redis.key"),
    key: z.string().min(1).max(1024),
    cursor: z.string().max(64).optional(),
  }),
]);

// ---- the grid's Apply: structured edits, never SQL from the browser ----------------------
// Names are checked here only for shape; the agent checks them against the real catalog
// inside the transaction. Values are parameters. At most 50 row edits per request.
const ident = z
  .string()
  .min(1)
  .refine((s) => Buffer.byteLength(s) <= 63 && !s.includes("\u0000"), "Bad name");
const cellValue = z.string().refine(bytes(8192), "Too long");
const keyRecord = z.record(ident, cellValue);
const rowEdit = z.discriminatedUnion("kind", [
  z.object({
    kind: z.literal("update"),
    key: keyRecord,
    changes: z
      .array(z.object({ column: ident, old: cellValue.nullable(), value: cellValue.nullable() }))
      .min(1)
      .max(200),
  }),
  z.object({
    kind: z.literal("insert"),
    values: z.array(z.object({ column: ident, value: cellValue.nullable() })).max(200),
  }),
  z.object({ kind: z.literal("delete"), key: keyRecord }),
]);

export const writeInput = z.discriminatedUnion("op", [
  z.object({
    op: z.literal("pg.batch"),
    schema: ident,
    table: ident,
    primaryKey: z.array(ident).min(1).max(32),
    edits: z.array(rowEdit).min(1).max(MAX_BATCH_EDITS),
    confirm: z.literal("simple"),
  }),
  z.object({
    op: z.literal("pg.exec"),
    sql: sqlText,
    params: z.array(param).max(50).optional(),
    confirm: z.enum(["simple", "typed"]),
    typedName: z.string().max(64).optional(),
  }),
  z.object({
    op: z.literal("redis.del"),
    keys: z.array(z.string().min(1).max(1024)).min(1).max(20),
    confirm: z.literal("simple"),
  }),
  z.object({
    op: z.literal("redis.expire"),
    key: z.string().min(1).max(1024),
    seconds: z.number().int().min(1).nullable(),
  }),
]);

type ReadBody = z.infer<typeof readInput>;
type WriteBody = z.infer<typeof writeInput>;
type Body = ReadBody | WriteBody;
type Ctx = Context<Env>;

// ---- fixed-string validation and errors ---------------------------------------

// Like input("json") but the body only says which field was wrong, never why or
// with what value.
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

const tooBig = bodyLimit({
  maxSize: 128 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// ---- helpers --------------------------------------------------------------------

export const MAX_OPEN_PER_USER = 3;
export const STALE_OPEN_MINUTES = 10; // a queued row older than this no longer counts
// How long a POST holds the connection for the answer before returning 202.
// An object so tests can shorten it.
export const browserTuning = { waitMs: 20_000 };

const STMT_KINDS = new Set([
  "select",
  "with",
  "insert",
  "update",
  "delete",
  "merge",
  "create",
  "alter",
  "drop",
  "truncate",
  "grant",
  "revoke",
  "copy",
  "explain",
  "show",
  "set",
  "call",
  "do",
  "values",
  "vacuum",
  "analyze",
  "comment",
  "refresh",
  "reindex",
]);

// First keyword from a fixed list, never anything else of the statement.
function stmtKind(text: string | undefined): string {
  if (!text) return "none";
  const m = /^(?:\s|--[^\r\n]*[\r\n]|\/\*[\s\S]*?\*\/)*([a-zA-Z]+)/.exec(text);
  const w = m?.[1]?.toLowerCase() ?? "";
  return STMT_KINDS.has(w) ? w : "other";
}

const AUDIT_ACTION: Record<string, string> = {
  "pg.schema": "database.schema",
  "pg.rows": "database.rows",
  "pg.count": "database.count",
  "pg.query": "database.query",
  "pg.exec": "database.write",
  "pg.batch": "database.write",
  "redis.scan": "database.redis.scan",
  "redis.key": "database.redis.get",
  "redis.del": "database.redis.delete",
  "redis.expire": "database.write",
};

// The edits of a pg.batch body as the shared builder wants them (no catalog on this side).
function batchOf(b: Extract<WriteBody, { op: "pg.batch" }>) {
  const meta = { schema: b.schema, table: b.table, primaryKey: b.primaryKey, columns: null };
  return { meta, edits: b.edits as RowEdit[] };
}

export function toInput(b: Body, resultKey: string): DbRequestInput {
  switch (b.op) {
    case "pg.batch": {
      const { meta, edits } = batchOf(b);
      const { batch, check } = buildBatch(meta, edits);
      return { op: "pg.exec", result_key: resultKey, batch, check, confirm: b.confirm };
    }
    case "pg.schema":
      return { op: b.op, result_key: resultKey };
    case "pg.rows":
      return {
        op: b.op,
        result_key: resultKey,
        schema: b.schema,
        table: b.table,
        filters: b.filters,
        sort: b.sort,
        page: b.page,
        page_size: b.pageSize,
      };
    case "pg.count":
      return {
        op: b.op,
        result_key: resultKey,
        schema: b.schema,
        table: b.table,
        filters: b.filters,
      };
    case "pg.query":
      return { op: b.op, result_key: resultKey, sql: b.sql, params: b.params, max_rows: b.maxRows };
    case "pg.exec":
      return {
        op: b.op,
        result_key: resultKey,
        sql: b.sql,
        params: b.params,
        confirm: b.confirm,
        typed_name: b.typedName,
      };
    case "redis.scan":
      return {
        op: b.op,
        result_key: resultKey,
        pattern: b.pattern,
        type: b.type,
        cursor: b.cursor,
        count: b.count,
      };
    case "redis.key":
      return { op: b.op, result_key: resultKey, key: b.key, cursor: b.cursor };
    case "redis.del":
      return { op: b.op, result_key: resultKey, keys: b.keys, confirm: b.confirm };
    case "redis.expire":
      return {
        op: b.op,
        result_key: resultKey,
        key: b.key,
        ...(b.seconds === null ? {} : { seconds: b.seconds }),
      };
  }
}

// Audit metadata: ids, ops, sizes. Never SQL, params, filter values, keys or rows.
// Statement count and the destructive flag come from the shared splitter and
// classifier (the agent decides for real); only numbers and booleans are kept.
function sqlFacts(text: string | undefined): { count: number; needsName: boolean } {
  if (text === undefined) return { count: 0, needsName: false };
  const s = splitSql(text);
  if (s.error !== undefined) return { count: 0, needsName: false };
  return { count: s.parts.length, needsName: s.parts.some((p) => classify(p).destructive) };
}

function auditMeta(b: Body, dbId: string, engine: string, mode: "read" | "write") {
  if (b.op === "pg.batch") {
    // Counts and the table only: never a key, a value or a column of the edits.
    return {
      databaseId: dbId,
      engine,
      op: "pg.exec",
      mode,
      stmtKind: "batch",
      statements: b.edits.length,
      destructive: false,
      table: `${b.schema}.${b.table}`,
    };
  }
  const sqlBody = "sql" in b ? b.sql : undefined;
  const facts = sqlFacts(sqlBody);
  const tbl = "table" in b ? `${b.schema}.${b.table}` : undefined;
  return {
    databaseId: dbId,
    engine,
    op: b.op,
    mode,
    stmtKind: stmtKind(sqlBody),
    ...(sqlBody !== undefined ? { statements: facts.count } : {}),
    destructive:
      b.op === "redis.del" || (b.op === "pg.exec" && (b.confirm === "typed" || facts.needsName)),
    ...(tbl ? { table: tbl } : {}),
    ...("filters" in b ? { filters: b.filters.map((f) => ({ column: f.column, op: f.op })) } : {}),
    ...(sqlBody !== undefined ? { sqlBytes: Buffer.byteLength(sqlBody) } : {}),
  };
}

// ---- reading a request's state --------------------------------------------------

export type Delivery =
  | { kind: "done"; body: DbResultBody }
  | { kind: "failed"; code: string }
  | { kind: "pending"; status: "queued" | "running" }
  | { kind: "gone" };

const CODE_RE = /^([a-z_]{3,24}|sqlstate:[0-9A-Z]{5})$/;

// The one place a result leaves the database: delete-returning, only for the
// requester, only before expiry. Then it is opened with the in-memory key.
export async function take(
  requestId: string,
  userId: string,
  dbId: string,
  projectId: string,
): Promise<Delivery> {
  const [r] = await db()
    .select({ status: dbRequests.status, errorCode: dbRequests.errorCode })
    .from(dbRequests)
    .where(
      and(
        eq(dbRequests.id, requestId),
        eq(dbRequests.userId, userId),
        eq(dbRequests.databaseId, dbId),
        eq(dbRequests.projectId, projectId),
      ),
    );
  if (!r) return { kind: "gone" };

  const got = await db()
    .delete(dbResults)
    .where(
      and(
        eq(dbResults.requestId, requestId),
        gt(dbResults.expiresAt, sql`now()`),
        sql`exists (select 1 from db_requests r where r.id = ${requestId} and r.user_id = ${userId})`,
      ),
    )
    .returning({ sealedBody: dbResults.sealedBody });
  const row = got[0];
  if (row) {
    const opened = await openResult(requestId, userId, row.sealedBody);
    if (opened.kind === "ok") return { kind: "done", body: opened.body };
    if (opened.kind === "too_large") return { kind: "failed", code: "too_large" };
    return { kind: "gone" }; // lost key (restart) or unreadable: run it again
  }

  if (r.status === "queued" || r.status === "running") return { kind: "pending", status: r.status };
  // Over: nothing to deliver. Tidy a leftover (expired) result and the key.
  dropResultKey(requestId);
  await db().delete(dbResults).where(eq(dbResults.requestId, requestId));
  if (r.status === "done") return { kind: "gone" }; // delivered already, or expired
  const code = r.errorCode && CODE_RE.test(r.errorCode) ? r.errorCode : r.status;
  return { kind: "failed", code };
}

function respond(c: Ctx, id: string, d: Delivery) {
  switch (d.kind) {
    case "done":
      // 200 is the result itself (a DbResultBody).
      return c.json(d.body, 200);
    case "failed":
      // The request ended without an answer: a fixed code, never a message.
      return c.json({ error: d.code }, 422);
    case "pending":
      return c.json({ id, status: d.status }, 202);
    case "gone":
      return c.json({ error: "not_found" as const }, 404);
  }
}

// ---- the routes ------------------------------------------------------------------

async function submit(c: Ctx, b: Body, mode: "read" | "write") {
  const user = c.get("user");
  const project = c.get("project");
  const slug = c.req.param("db") ?? "";

  if (b.op === "pg.batch") {
    const { meta, edits } = batchOf(b);
    if (validateEdits(meta, edits) !== null) {
      return c.json({ error: "bad_request" as const, issues: [{ path: "edits" }] }, 400);
    }
  }

  const [d] = await db()
    .select({ id: databases.id, kind: databases.kind, status: databases.status })
    .from(databases)
    .where(and(eq(databases.projectId, project.id), eq(databases.slug, slug)));
  if (!d) return c.json({ error: "not_found" as const }, 404);

  const engine = b.op.startsWith("redis.") ? "redis" : "postgres";
  if (d.kind !== engine) return c.json({ error: "bad_request" as const, issues: [] }, 400);
  if (d.status !== "ready") return c.json({ error: "db_unreachable" as const }, 409);
  if (b.op === "pg.exec" && b.confirm === "typed" && b.typedName !== slug) {
    return c.json({ error: "needs_confirm" as const }, 400);
  }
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
          op: b.op === "pg.batch" ? "pg.exec" : b.op,
          mode,
          sealedInput: Buffer.from(sealed.sealed),
          keyId: sealed.keyId,
        })
        .returning({ id: dbRequests.id });
      if (!row) throw new Error("insert");
      // Hold the result key BEFORE the job exists: without it nobody could ever
      // open the answer, and a write would run with its result already lost.
      // Failing here rolls the transaction back, so no job is queued.
      if (!key.hold(row.id, user.id)) throw new ApiError(503, "busy");
      heldId = row.id;
      await tx.insert(jobs).values({
        type: mode === "write" ? "db_write" : "db_read",
        payload: { request_id: row.id },
        projectId: project.id,
        requestedBy: user.id,
      });
      await audit(tx, {
        actorId: user.id,
        projectId: project.id,
        action: AUDIT_ACTION[b.op] ?? "database.query",
        target: slug,
        metadata: auditMeta(b, d.id, engine, mode),
      });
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
  await dbHub.waitFor(
    id,
    browserTuning.waitMs,
    async () => {
      last = await take(id, user.id, d.id, project.id);
      return last.kind !== "pending";
    },
    signal,
  );
  // The client went away while we waited (it cannot know the id yet): stop the
  // query and free the user's slot. A response already sent, even a 202, is not
  // an abort, so this only runs while the POST itself is still open.
  if (signal.aborted && last.kind === "pending") {
    await cancelMine(id, user.id, d.id, project.id).catch(() => {});
  }
  return respond(c, id, last);
}

// Cancels the requester's own request. Queued: never runs (and its job is
// cancelled). Running: the agent is asked to stop the query. Either way the
// result key and any stored result are dropped. null: not theirs.
export async function cancelMine(id: string, userId: string, dbId: string, projectId: string) {
  const mine = and(
    eq(dbRequests.id, id),
    eq(dbRequests.userId, userId),
    eq(dbRequests.databaseId, dbId),
    eq(dbRequests.projectId, projectId),
  );
  const out = await db().transaction(async (tx) => {
    const [r] = await tx
      .select({ status: dbRequests.status })
      .from(dbRequests)
      .where(mine)
      .for("update");
    if (!r) return null;
    if (r.status === "queued") {
      await tx
        .update(dbRequests)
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
      await tx.update(dbRequests).set({ cancelRequested: true }).where(mine);
      return "cancelling";
    }
    return r.status;
  });
  if (!out) return null;
  // Whatever happens next, the user asked not to see it.
  dropResultKey(id);
  await db().delete(dbResults).where(eq(dbResults.requestId, id));
  return out;
}

async function dbIdOf(c: Ctx): Promise<string | null> {
  const [d] = await db()
    .select({ id: databases.id })
    .from(databases)
    .where(
      and(
        eq(databases.projectId, c.get("project").id),
        eq(databases.slug, c.req.param("db") ?? ""),
      ),
    );
  return d?.id ?? null;
}

const BROWSE = "/projects/:slug/databases/:db/browse";

export const dbBrowserRoutes = new Hono<Env>()
  .use(`${BROWSE}/*`, noStore)
  .post(
    `${BROWSE}/read`,
    requireCan("database.read"),
    limit("dbread", "user"),
    tooBig,
    input("param", dbParam),
    parseJson,
    bodyInput(readInput),
    (c) => submit(c, c.req.valid("json"), "read"),
  )
  .post(
    `${BROWSE}/write`,
    requireCan("database.write"),
    limit("dbwrite", "user"),
    tooBig,
    input("param", dbParam),
    parseJson,
    bodyInput(writeInput),
    (c) => submit(c, c.req.valid("json"), "write"),
  )
  .get(
    `${BROWSE}/requests/:id`,
    requireCan("database.read"),
    input("param", reqParam),
    async (c) => {
      const dbId = await dbIdOf(c);
      if (!dbId) return c.json({ error: "not_found" as const }, 404);
      const id = c.req.valid("param").id;
      return respond(c, id, await take(id, c.get("user").id, dbId, c.get("project").id));
    },
  )
  .post(
    `${BROWSE}/requests/:id/cancel`,
    requireCan("database.read"),
    input("param", reqParam),
    async (c) => {
      const dbId = await dbIdOf(c);
      if (!dbId) return c.json({ error: "not_found" as const }, 404);
      const id = c.req.valid("param").id;
      const out = await cancelMine(id, c.get("user").id, dbId, c.get("project").id);
      if (!out) return c.json({ error: "not_found" as const }, 404);
      return c.json({ id, status: out }, out === "cancelling" ? 202 : 200);
    },
  )
  // Every error from this group is a fixed code: no message, stack or SQL from the
  // driver (drizzle puts the query and its parameters in its error messages).
  .onError((err, c) => {
    c.header("Cache-Control", "no-store");
    if (err instanceof ApiError) return c.json({ error: err.code, ...err.extra }, err.status);
    if (err instanceof HTTPException) {
      return err.status === 413
        ? c.json({ error: "too_large" as const }, 413)
        : c.json({ error: "bad_request" as const }, 400);
    }
    console.error("db-browser: internal error", err instanceof Error ? err.name : "unknown");
    return c.json({ error: "internal" as const }, 500);
  });
