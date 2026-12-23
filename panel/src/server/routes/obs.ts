import { zValidator } from "@hono/zod-validator";
import { and, asc, desc, eq, gt, inArray, lt, sql } from "drizzle-orm";
import { type Context, Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { createMiddleware } from "hono/factory";
import { HTTPException } from "hono/http-exception";
import { streamSSE } from "hono/streaming";
import { z } from "zod";
import type {
  ObsLogsResult,
  ObsMetricsResult,
  ObsRequestInput,
  ObsTailBatch,
} from "../../shared/contracts";
import {
  LOG_RANGES,
  METRIC_RANGES,
  OPEN_LOGS_PER_USER,
  OPEN_METRICS_PER_USER,
  REQUESTS_PER_MINUTE,
  validSearch,
} from "../../shared/obs";
import { audit } from "../audit";
import { auth } from "../auth";
import {
  appRuntimeEvents,
  apps,
  auditLog,
  databases,
  db,
  jobs,
  obsRequests,
  obsResults,
  sessions,
  users,
} from "../db";
import { checkAccess } from "../gate";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import {
  acquireStream,
  bodyDigest,
  Coalescer,
  METRICS_MAX_ENTRIES,
  METRICS_TTL_MS,
  metricsKey,
  TtlCache,
} from "../obs/cache";
import { obsHub } from "../obs/hub";
import {
  dropResultKey,
  heldKeyCount,
  MAX_KEYS,
  newResultKey,
  openMany,
  openOnce,
  touchResultKey,
} from "../obs/resultkeys";
import {
  type Action,
  can,
  crashLinesAction,
  type ObsKind,
  type ObsTarget,
  obsAction,
} from "../permissions";
import { limit } from "../ratelimit";
import { ApiError, slugSchema } from "../rules";
import { seal } from "../seal";
import { enforceCap } from "../sessions";
import { databaseSlug } from "./databases";

// The observability API, for apps and managed databases. The panel
// never talks to Docker, Loki or Prometheus. It writes an obs_requests row and a
// job; the agent answers with a body sealed to a per-request key that only this
// process holds (obs/resultkeys.ts).
//
// Search text, range and cursor travel ONLY inside sealed_input: not in a column,
// a job payload, a URL query string, an audit row or a log line. Every error body
// is a fixed code. Nothing here ever logs a line, a search, a key or a body.

type Ctx = Context<Env>;
type Target = { kind: ObsTarget; id: string; slug: string };

// ---- tuning (an object so tests can shorten it) ------------------------------------

export const obsTuning = {
  waitMs: 20_000, // how long a POST holds the connection for the answer before 202
  recheckMs: 30_000, // a live stream re-checks sign-in, blocked state and role this often
  bumpMs: 10_000, // last_seen_at
  keepaliveMs: 15_000,
  writeTimeoutMs: 10_000, // a client that cannot take a write in this time is dropped
  detachGraceMs: 10_000, // after the last stream of a tail goes, the tail is ended
  batchPage: 20, // sealed batches read per round (bounds memory)
};

// ---- validation -----------------------------------------------------------------------

const isoTime = z.iso.datetime({ offset: true });
const MAX_WINDOW_MS = 31 * 86_400_000;

export const logsBody = z
  .object({
    range: z.enum(LOG_RANGES).optional(),
    from: isoTime.optional(),
    to: isoTime.optional(),
    search: z
      .string()
      .max(2000)
      .refine((s) => validSearch(s), "invalid")
      .optional(),
    case_sensitive: z.boolean().optional(),
    stream: z.enum(["", "stdout", "stderr"]).optional(),
    cursor: z.string().min(1).max(2048).optional(),
  })
  .strict()
  .refine((b) => (b.range !== undefined) !== (b.from !== undefined && b.to !== undefined), {
    path: ["range"],
    message: "range or from and to",
  })
  .refine((b) => (b.range === undefined ? b.from !== undefined && b.to !== undefined : true), {
    path: ["from"],
    message: "from and to together",
  })
  .refine(
    (b) => {
      if (b.from === undefined || b.to === undefined) return true;
      const f = Date.parse(b.from);
      const t = Date.parse(b.to);
      return f < t && t - f <= MAX_WINDOW_MS;
    },
    { path: ["to"], message: "window" },
  );

export const metricsBody = z.object({ range: z.enum(METRIC_RANGES) }).strict();

const appParam = z.object({ slug: z.string(), app: slugSchema });
const dbParam = z.object({ slug: z.string(), db: databaseSlug });
const appReqParam = appParam.extend({ id: z.uuid() });
const dbReqParam = dbParam.extend({ id: z.uuid() });
const crashQuery = z.object({
  cursor: z.coerce.number().int().min(1).max(Number.MAX_SAFE_INTEGER).optional(),
});
const lastEventId = z.coerce.number().int().min(-1).max(2_147_483_647);

// Like input("json"), but the body only says which field was wrong, never why or
// with what value (a search string must not be echoed or logged).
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

const parseJson = createMiddleware<Env>(async (c, next) => {
  try {
    await c.req.json();
  } catch {
    return c.json({ error: "bad_request" as const, issues: [] }, 400);
  }
  return next();
});

const noStore = createMiddleware<Env>(async (c, next) => {
  c.header("Cache-Control", "no-store");
  return next();
});

const tooBig = bodyLimit({
  maxSize: 16 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// ---- targets ---------------------------------------------------------------------------

// The target must be in the URL's project. Anything else is the same 404 as one
// that does not exist.
async function resolveTarget(c: Ctx, kind: ObsTarget): Promise<Target | null> {
  const project = c.get("project");
  if (kind === "app") {
    const slug = c.req.param("app") ?? "";
    const [row] = await db()
      .select({ id: apps.id })
      .from(apps)
      .where(and(eq(apps.projectId, project.id), eq(apps.slug, slug)));
    return row ? { kind, id: row.id, slug } : null;
  }
  const slug = c.req.param("db") ?? "";
  const [row] = await db()
    .select({ id: databases.id })
    .from(databases)
    .where(and(eq(databases.projectId, project.id), eq(databases.slug, slug)));
  return row ? { kind, id: row.id, slug } : null;
}

const targetCols = (t: Target) =>
  t.kind === "app" ? { appId: t.id, databaseId: null } : { appId: null, databaseId: t.id };

const targetMatch = (t: Target) =>
  t.kind === "app" ? eq(obsRequests.appId, t.id) : eq(obsRequests.databaseId, t.id);

// A request row that is this user's, in this project, about this target and kind.
const mine = (id: string, userId: string, projectId: string, t: Target, kind: ObsKind) =>
  and(
    eq(obsRequests.id, id),
    eq(obsRequests.userId, userId),
    eq(obsRequests.projectId, projectId),
    targetMatch(t),
    eq(obsRequests.kind, kind),
  );

// ---- deliveries -------------------------------------------------------------------------

type Delivery<T> =
  | { kind: "done"; body: T }
  | { kind: "failed"; code: string }
  | { kind: "pending"; status: "queued" | "running" }
  | { kind: "gone" };

type Done<T> = { id: string; d: Delivery<T> };

const CODE_RE = /^[a-z_]{3,24}$/;

// The one place a query's answer leaves the database: only for the requester, only
// before expiry, deleted as it is taken, then opened with the in-memory key.
async function take<T>(
  id: string,
  user: string,
  project: string,
  t: Target,
  kind: "logs" | "metrics",
): Promise<Delivery<T>> {
  const [r] = await db()
    .select({ status: obsRequests.status, errorCode: obsRequests.errorCode })
    .from(obsRequests)
    .where(mine(id, user, project, t, kind));
  if (!r) return { kind: "gone" };

  const got = await db()
    .delete(obsResults)
    .where(
      and(
        eq(obsResults.requestId, id),
        gt(obsResults.expiresAt, sql`now()`),
        sql`exists (select 1 from obs_requests r where r.id = ${id} and r.user_id = ${user})`,
      ),
    )
    .returning({ sealedBody: obsResults.sealedBody });
  const row = got[0];
  if (row) {
    const opened = await openOnce<T>(id, user, row.sealedBody);
    if (opened.kind === "ok") return { kind: "done", body: opened.body };
    if (opened.kind === "too_large") return { kind: "failed", code: "too_large" };
    return { kind: "gone" }; // lost key (restart) or unreadable: ask again
  }

  if (r.status === "queued" || r.status === "running") return { kind: "pending", status: r.status };
  dropResultKey(id);
  await db().delete(obsResults).where(eq(obsResults.requestId, id));
  if (r.status === "done") return { kind: "gone" }; // delivered already, or expired
  const code = r.errorCode && CODE_RE.test(r.errorCode) ? r.errorCode : r.status;
  return { kind: "failed", code };
}

function respond<T>(c: Ctx, id: string, d: Delivery<T>) {
  switch (d.kind) {
    case "done":
      // 200 is the result itself (an ObsLogsResult or ObsMetricsResult).
      return c.json(d.body as object, 200);
    case "failed":
      return c.json({ error: d.code }, 422);
    case "pending":
      return c.json({ id, status: d.status }, 202);
    case "gone":
      return c.json({ error: "not_found" as const }, 404);
  }
}

// ---- creating a request -------------------------------------------------------------------

// The database's tail-limit trigger raises check_violation with this exact message.
// Other check violations (error_code, status, ...) have other messages and constraint
// names and must not be mistaken for it.
export function isTailLimit(err: unknown): boolean {
  let e: unknown = err;
  for (let i = 0; i < 3 && e; i++) {
    const x = e as { code?: string; message?: string; constraint_name?: string; cause?: unknown };
    if (x.code === "23514" && x.message === "tail limit reached" && !x.constraint_name) return true;
    e = x.cause;
  }
  return false;
}

type Created = { id: string } | "rate_limited" | "too_many_open" | "tail_limit";

async function createRequest(
  c: Ctx,
  t: Target,
  kind: ObsKind,
  inputBody: Omit<ObsRequestInput, "result_key">,
  auditFacts?: Record<string, unknown>,
): Promise<{ created: Created; dropKey: () => void }> {
  const user = c.get("user");
  const project = c.get("project");
  const key = await newResultKey();
  let heldId: string | undefined;
  const dropKey = () => (heldId ? dropResultKey(heldId) : key.discard());

  if (heldKeyCount() >= MAX_KEYS) {
    key.discard();
    throw new ApiError(503, "busy");
  }
  let sealed: Awaited<ReturnType<typeof seal>>;
  try {
    const body: ObsRequestInput = { result_key: key.resultKey, ...inputBody };
    sealed = await seal(JSON.stringify(body));
  } catch (e) {
    key.discard();
    if (e instanceof ApiError) throw new ApiError(503, "not_configured");
    throw e;
  }

  let created: Created;
  try {
    created = await db().transaction(async (tx) => {
      // Serialise this user's requests so the per-minute cap cannot be raced past.
      await tx.execute(
        sql`select pg_advisory_xact_lock(hashtextextended(${`obsreq:${user.id}`}, 0))`,
      );
      const [recent] = await tx
        .select({ n: sql<number>`count(*)::int` })
        .from(obsRequests)
        .where(
          and(
            eq(obsRequests.userId, user.id),
            sql`${obsRequests.createdAt} > now() - interval '1 minute'`,
          ),
        );
      if ((recent?.n ?? 0) >= REQUESTS_PER_MINUTE) return "rate_limited" as const;
      // At most 2 open logs queries and 3 open metrics queries at once. A request
      // the user cancelled does not count, even if the agent has not stopped it yet
      // (it may be offline), and neither does one that has outlived its answer's
      // 2 minute life: a stale row must not lock anyone out. Tails have their own limits.
      if (kind !== "tail") {
        const [open] = await tx
          .select({ n: sql<number>`count(*)::int` })
          .from(obsRequests)
          .where(
            and(
              eq(obsRequests.userId, user.id),
              eq(obsRequests.kind, kind),
              inArray(obsRequests.status, ["queued", "running"]),
              eq(obsRequests.cancelRequested, false),
              sql`${obsRequests.createdAt} > now() - interval '3 minutes'`,
            ),
          );
        const cap = kind === "logs" ? OPEN_LOGS_PER_USER : OPEN_METRICS_PER_USER;
        if ((open?.n ?? 0) >= cap) return "too_many_open" as const;
      }
      const [row] = await tx
        .insert(obsRequests)
        .values({
          projectId: project.id,
          ...targetCols(t),
          userId: user.id,
          kind,
          sealedInput: Buffer.from(sealed.sealed),
          keyId: sealed.keyId,
          ...(kind === "tail" ? { lastSeenAt: new Date() } : {}),
        })
        .returning({ id: obsRequests.id });
      if (!row) throw new Error("insert");
      // Hold the key BEFORE the job exists: without it nobody could open the answer.
      // Failing here rolls the transaction back, so no job is queued.
      if (!key.hold(row.id, user.id)) throw new ApiError(503, "busy");
      heldId = row.id;
      await tx.insert(jobs).values({
        type: kind === "logs" ? "logs_query" : kind === "metrics" ? "metrics_query" : "logs_tail",
        payload: { request_id: row.id },
        projectId: project.id,
        requestedBy: user.id,
      });
      if (kind === "tail" || kind === "logs") {
        // At most one audit row per user, action and target per 10 minutes (the
        // advisory lock above makes the check and the insert one step per user).
        const action = kind === "tail" ? "logs.tail" : "logs.query";
        const [seen] = await tx
          .select({ n: sql<number>`count(*)::int` })
          .from(auditLog)
          .where(
            and(
              eq(auditLog.actorId, user.id),
              eq(auditLog.action, action),
              sql`${auditLog.metadata}->>'targetId' = ${t.id}`,
              sql`${auditLog.ts} > now() - interval '10 minutes'`,
            ),
          );
        if ((seen?.n ?? 0) === 0) {
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action,
            target: t.slug,
            metadata: { kind: t.kind, targetId: t.id, ...(kind === "logs" ? auditFacts : {}) },
          });
        }
      }
      return row;
    });
  } catch (e) {
    dropKey();
    if (kind === "tail" && isTailLimit(e)) return { created: "tail_limit", dropKey };
    throw e;
  }
  if (created === "rate_limited" || created === "too_many_open") dropKey();
  return { created, dropKey };
}

// Cancels the requester's own request: queued never runs (its job is cancelled),
// running is asked to stop. Either way the key and any stored result are dropped.
// null: not theirs.
async function cancelMine(id: string, user: string, project: string, t: Target, kind: ObsKind) {
  const where = mine(id, user, project, t, kind);
  const out = await db().transaction(async (tx) => {
    const [r] = await tx
      .select({ status: obsRequests.status })
      .from(obsRequests)
      .where(where)
      .for("update");
    if (!r) return null;
    if (r.status === "queued") {
      await tx
        .update(obsRequests)
        .set({
          status: "cancelled",
          cancelRequested: true,
          finishedAt: new Date(),
          sealedInput: null,
        })
        .where(where);
      await tx
        .update(jobs)
        .set({ status: "cancelled", finishedAt: new Date() })
        .where(and(sql`${jobs.payload}->>'request_id' = ${id}`, eq(jobs.status, "queued")));
      return "cancelled";
    }
    if (r.status === "running") {
      await tx.update(obsRequests).set({ cancelRequested: true }).where(where);
      return "cancelling";
    }
    return r.status;
  });
  if (!out) return null;
  dropResultKey(id);
  await db().delete(obsResults).where(eq(obsResults.requestId, id));
  return out;
}

// ---- history and metrics -------------------------------------------------------------------

const logsShared = new Coalescer<Done<ObsLogsResult>>();
const metricsCache = new TtlCache<ObsMetricsResult>(METRICS_TTL_MS, METRICS_MAX_ENTRIES);
export function resetObsCaches(): void {
  metricsCache.clear();
}

async function waitFor<T>(
  id: string,
  user: string,
  project: string,
  t: Target,
  kind: "logs" | "metrics",
  signal: AbortSignal,
): Promise<Delivery<T>> {
  let last: Delivery<T> = { kind: "pending", status: "queued" };
  await obsHub.waitFor(
    id,
    obsTuning.waitMs,
    async () => {
      last = await take<T>(id, user, project, t, kind);
      return last.kind !== "pending";
    },
    signal,
  );
  // Everyone waiting went away: stop the query and free the slot.
  if (signal.aborted && last.kind === "pending") {
    await cancelMine(id, user, project, t, kind).catch(() => {});
  }
  return last;
}

async function logsQuery(c: Ctx, t: Target, b: z.infer<typeof logsBody>) {
  const user = c.get("user");
  const project = c.get("project");
  const body: Omit<ObsRequestInput, "result_key"> = {
    ...(b.range ? { range: b.range } : {}),
    ...(b.from && b.to
      ? { from: new Date(b.from).toISOString(), to: new Date(b.to).toISOString() }
      : {}),
    ...(b.search !== undefined ? { search: b.search } : {}),
    ...(b.case_sensitive ? { case_sensitive: true } : {}),
    ...(b.stream ? { stream: b.stream } : {}),
    ...(b.cursor ? { cursor: b.cursor } : {}),
  };
  // In-memory only: the digest of who asked what, so a double click is one request.
  const digest = bodyDigest(user.id, t.id, JSON.stringify(body));
  const shared = logsShared.join(digest, async (signal) => {
    const { created } = await createRequest(c, t, "logs", body, {
      has_search: b.search !== undefined,
      range: b.range ?? "window",
    });
    if (typeof created === "string") return { id: "", d: { kind: "failed", code: created } };
    const d = await waitFor<ObsLogsResult>(created.id, user.id, project.id, t, "logs", signal);
    return { id: created.id, d };
  });
  const gone = () => logsShared.leave(shared);
  c.req.raw.signal.addEventListener("abort", gone, { once: true });
  let out: Done<ObsLogsResult>;
  try {
    out = await shared.promise;
  } finally {
    c.req.raw.signal.removeEventListener("abort", gone);
  }
  if (out.d.kind === "failed" && out.id === "") {
    return c.json({ error: out.d.code }, 429);
  }
  return respond(c, out.id, out.d);
}

async function metricsQuery(c: Ctx, t: Target, b: z.infer<typeof metricsBody>) {
  const user = c.get("user");
  const project = c.get("project");
  // The route already checked this user may read this target's metrics, and the key
  // holds the target's own id, so a cached answer is the right target's.
  const ck = metricsKey(t.kind, t.id, b.range);
  const hit = metricsCache.get(ck);
  if (hit) return c.json(hit, 200);

  const { created } = await createRequest(c, t, "metrics", { range: b.range });
  if (created === "rate_limited") return c.json({ error: "rate_limited" as const }, 429);
  if (created === "too_many_open") return c.json({ error: "too_many_open" as const }, 429);
  if (created === "tail_limit") return c.json({ error: "tail_limit" as const }, 429);
  const d = await waitFor<ObsMetricsResult>(
    created.id,
    user.id,
    project.id,
    t,
    "metrics",
    c.req.raw.signal,
  );
  if (d.kind === "done" && !d.body.unavailable) metricsCache.set(ck, d.body);
  return respond(c, created.id, d);
}

async function pollQuery(c: Ctx, t: Target, id: string, kind: "logs" | "metrics") {
  const user = c.get("user");
  const project = c.get("project");
  const d = await take<ObsLogsResult | ObsMetricsResult>(id, user.id, project.id, t, kind);
  // A polled metrics answer is not cached: its range is sealed input.
  return respond(c, id, d);
}

async function cancelQuery(c: Ctx, t: Target, id: string, kind: "logs" | "metrics") {
  const out = await cancelMine(id, c.get("user").id, c.get("project").id, t, kind);
  if (!out) return c.json({ error: "not_found" as const }, 404);
  return c.json({ id, status: out }, out === "cancelling" ? 202 : 200);
}

// ---- live tail -----------------------------------------------------------------------------

async function tailStart(c: Ctx, t: Target) {
  const { created } = await createRequest(c, t, "tail", {});
  if (created === "rate_limited") return c.json({ error: "rate_limited" as const }, 429);
  if (created === "too_many_open") return c.json({ error: "too_many_open" as const }, 429);
  if (created === "tail_limit") return c.json({ error: "tail_limit" as const }, 429);
  return c.json({ id: created.id }, 201);
}

// Streams of one tail that are attached right now. When the last one goes the tail is
// ended after a short grace (a browser reconnect with Last-Event-ID picks it up again).
const attached = new Map<string, number>();
const detachTimers = new Map<string, ReturnType<typeof setTimeout>>();

function attach(id: string) {
  attached.set(id, (attached.get(id) ?? 0) + 1);
  const t = detachTimers.get(id);
  if (t) {
    clearTimeout(t);
    detachTimers.delete(id);
  }
}

function detach(id: string, end: () => Promise<unknown>) {
  const n = (attached.get(id) ?? 1) - 1;
  if (n > 0) {
    attached.set(id, n);
    return;
  }
  attached.delete(id);
  const timer = setTimeout(() => {
    detachTimers.delete(id);
    end().catch(() => {});
  }, obsTuning.detachGraceMs);
  timer.unref();
  detachTimers.set(id, timer);
}

type Access = "ok" | "signed_out" | "blocked" | "forbidden";

// Sign-in, blocked state and role, from the database, right now.
async function stillAllowed(
  userId: string,
  sessionId: string,
  projectId: string,
  action: Action,
): Promise<Access> {
  const [s] = await db()
    .select({ id: sessions.id, createdAt: sessions.createdAt })
    .from(sessions)
    .where(
      and(
        eq(sessions.id, sessionId),
        eq(sessions.userId, userId),
        gt(sessions.expiresAt, sql`now()`),
      ),
    );
  if (!s) return "signed_out";
  // The same 30-day cap the gate enforces (sessions.ts).
  if (await enforceCap(s.id, s.createdAt)) return "signed_out";
  if ((await checkAccess(db(), userId)) !== "allowed") return "blocked";
  const [u] = await db()
    .select({ isPlatformAdmin: users.isPlatformAdmin })
    .from(users)
    .where(eq(users.id, userId));
  if (!u) return "signed_out";
  return (await can(db(), { id: userId, isPlatformAdmin: u.isPlatformAdmin }, projectId, action))
    ? "ok"
    : "forbidden";
}

async function tailStream(c: Ctx, t: Target, id: string) {
  const user = c.get("user");
  const project = c.get("project");
  const action = obsAction("tail", t.kind);

  const [row] = await db()
    .select({ status: obsRequests.status })
    .from(obsRequests)
    .where(mine(id, user.id, project.id, t, "tail"));
  if (!row) return c.json({ error: "not_found" as const }, 404);

  const session = await auth().api.getSession({ headers: c.req.raw.headers });
  if (!session) return c.json({ error: "unauthenticated" as const }, 401);
  const sessionId = session.session.id;

  const release = acquireStream(user.id);
  if (!release) return c.json({ error: "too_many_streams" as const }, 429);

  const header = c.req.header("last-event-id");
  const parsed = header === undefined ? null : lastEventId.safeParse(header);
  let last = parsed?.success ? parsed.data : -1;

  const endTail = () => cancelMine(id, user.id, project.id, t, "tail");
  attach(id);
  let cleaned = false;
  const cleanup = () => {
    if (cleaned) return;
    cleaned = true;
    detach(id, endTail);
    release();
  };

  c.header("X-Accel-Buffering", "no");
  c.header("Cache-Control", "no-store");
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
      stream.onAbort(() => {
        aborted = true;
        wakeUp?.();
      });
      // A write that does not complete (a stalled reader) drops the stream: nothing
      // is buffered for a slow client beyond one page of batches.
      const send = async (msg: { id?: string; event?: string; data: string }) => {
        const ok = await Promise.race([
          stream.writeSSE(msg).then(() => true),
          new Promise<boolean>((r) => {
            const t2 = setTimeout(() => r(false), obsTuning.writeTimeoutMs);
            t2.unref();
          }),
        ]);
        if (!ok) aborted = true;
      };
      const finish = async (event: string, reason: string) => {
        await send({ event, data: JSON.stringify({ reason }) });
      };
      let unsubscribe: (() => void) | null = null;
      let lastBump = 0;
      let lastCheck = Date.now();
      try {
        unsubscribe = await obsHub.subscribe(id, wake);
        while (!aborted) {
          pending = false;
          const now = Date.now();

          // Access first: a lost sign-in, a block or a lost role ends the tail.
          if (now - lastCheck >= obsTuning.recheckMs) {
            lastCheck = now;
            const a = await stillAllowed(user.id, sessionId, project.id, action);
            if (a !== "ok") {
              await endTail().catch(() => {});
              await finish("end", a);
              return;
            }
          }
          if (now - lastBump >= obsTuning.bumpMs) {
            lastBump = now;
            await db()
              .update(obsRequests)
              .set({ lastSeenAt: new Date() })
              .where(
                and(eq(obsRequests.id, id), sql`${obsRequests.status} in ('queued', 'running')`),
              );
          }
          if (!touchResultKey(id, user.id)) {
            await finish("gone", "key_lost");
            await endTail().catch(() => {});
            return;
          }

          // Status before rows: a finished status read first means the read below sees everything.
          const [r] = await db()
            .select({ status: obsRequests.status, errorCode: obsRequests.errorCode })
            .from(obsRequests)
            .where(mine(id, user.id, project.id, t, "tail"));
          if (!r) {
            await finish("gone", "request_gone");
            return;
          }
          const over = !["queued", "running"].includes(r.status);

          for (;;) {
            const rows = await db()
              .select({ seq: obsResults.seq, sealedBody: obsResults.sealedBody })
              .from(obsResults)
              .where(
                and(
                  eq(obsResults.requestId, id),
                  gt(obsResults.seq, last),
                  gt(obsResults.expiresAt, sql`now()`),
                ),
              )
              .orderBy(asc(obsResults.seq))
              .limit(obsTuning.batchPage);
            let ended: string | undefined;
            for (const b of rows) {
              if (aborted) return;
              const opened = await openMany<ObsTailBatch>(id, user.id, b.sealedBody);
              if (opened.kind !== "ok") {
                await finish("gone", opened.kind);
                await endTail().catch(() => {});
                return;
              }
              await send({ id: String(b.seq), event: "batch", data: JSON.stringify(opened.body) });
              last = b.seq;
              if (opened.body.ended) ended = opened.body.ended;
            }
            if (ended !== undefined) {
              await finish("end", ended);
              return;
            }
            if (rows.length < obsTuning.batchPage) break;
          }

          if (over) {
            await finish("end", r.errorCode && CODE_RE.test(r.errorCode) ? r.errorCode : r.status);
            return;
          }

          if (!pending && !aborted) {
            await new Promise<void>((resolve) => {
              const timer = setTimeout(resolve, Math.min(obsTuning.keepaliveMs, obsTuning.bumpMs));
              timer.unref();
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
        cleanup();
      }
    },
    async () => {
      // A write failed (the client is gone).
      cleanup();
    },
  );
}

async function tailEnd(c: Ctx, t: Target, id: string) {
  const out = await cancelMine(id, c.get("user").id, c.get("project").id, t, "tail");
  if (!out) return c.json({ error: "not_found" as const }, 404);
  return c.json({ id, status: out }, out === "cancelling" ? 202 : 200);
}

// ---- crashes ---------------------------------------------------------------------------------

const CRASH_PAGE = 50;

async function crashes(c: Ctx, t: Target) {
  const user = c.get("user");
  const project = c.get("project");
  const { cursor } = crashQuery.parse(c.req.query());
  // Facts for everyone with metrics.view; the last lines are log text, so they need
  // the logs action for this kind of target.
  const withLines = await can(db(), user, project.id, crashLinesAction(t.kind));
  const where = and(
    eq(appRuntimeEvents.projectId, project.id),
    t.kind === "app" ? eq(appRuntimeEvents.appId, t.id) : eq(appRuntimeEvents.databaseId, t.id),
    cursor === undefined ? undefined : lt(appRuntimeEvents.id, cursor),
  );
  const rows = await db()
    .select({
      id: appRuntimeEvents.id,
      kind: appRuntimeEvents.kind,
      exitCode: appRuntimeEvents.exitCode,
      oomKilled: appRuntimeEvents.oomKilled,
      restartCount: appRuntimeEvents.restartCount,
      uptimeSeconds: appRuntimeEvents.uptimeSeconds,
      occurredAt: appRuntimeEvents.occurredAt,
      deploymentId: appRuntimeEvents.deploymentId,
      ...(withLines ? { lastLines: appRuntimeEvents.lastLines } : {}),
    })
    .from(appRuntimeEvents)
    .where(where)
    .orderBy(desc(appRuntimeEvents.id))
    .limit(CRASH_PAGE + 1);
  const page = rows.slice(0, CRASH_PAGE);
  return c.json({
    crashes: page,
    linesVisible: withLines,
    nextCursor: rows.length > CRASH_PAGE ? (page[page.length - 1]?.id ?? null) : null,
  });
}

// ---- routes -----------------------------------------------------------------------------------

const A = "/projects/:slug/apps/:app";
const D = "/projects/:slug/databases/:db";

const appLogs = requireCan(obsAction("logs", "app"));
const dbLogs = requireCan(obsAction("logs", "database"));
const appTail = requireCan(obsAction("tail", "app"));
const dbTail = requireCan(obsAction("tail", "database"));
const metricsView = requireCan(obsAction("metrics", "app")); // metrics.view for both

const withTarget =
  <R extends Response | Promise<Response>>(kind: ObsTarget, fn: (c: Ctx, t: Target) => R) =>
  async (c: Ctx) => {
    const t = await resolveTarget(c, kind);
    if (!t) return c.json({ error: "not_found" as const }, 404);
    return fn(c, t);
  };

const idOf = (c: Ctx) => c.req.param("id") ?? "";
const json = <T>(c: Ctx) => (c.req as unknown as { valid(k: "json"): T }).valid("json");

export const obsRoutes = new Hono<Env>()
  .use(`${A}/*`, noStore)
  .use(`${D}/*`, noStore)
  // ---- apps
  .post(
    `${A}/logs/query`,
    appLogs,
    limit("logsearch", "user"),
    tooBig,
    input("param", appParam),
    parseJson,
    bodyInput(logsBody),
    withTarget("app", (c, t) => logsQuery(c, t, json<z.infer<typeof logsBody>>(c))),
  )
  .get(
    `${A}/logs/query/:id`,
    appLogs,
    input("param", appReqParam),
    withTarget("app", (c, t) => pollQuery(c, t, idOf(c), "logs")),
  )
  .delete(
    `${A}/logs/query/:id`,
    appLogs,
    input("param", appReqParam),
    withTarget("app", (c, t) => cancelQuery(c, t, idOf(c), "logs")),
  )
  .post(
    `${A}/metrics/query`,
    metricsView,
    tooBig,
    input("param", appParam),
    parseJson,
    bodyInput(metricsBody),
    withTarget("app", (c, t) => metricsQuery(c, t, json<z.infer<typeof metricsBody>>(c))),
  )
  .get(
    `${A}/metrics/query/:id`,
    metricsView,
    input("param", appReqParam),
    withTarget("app", (c, t) => pollQuery(c, t, idOf(c), "metrics")),
  )
  .delete(
    `${A}/metrics/query/:id`,
    metricsView,
    input("param", appReqParam),
    withTarget("app", (c, t) => cancelQuery(c, t, idOf(c), "metrics")),
  )
  .post(
    `${A}/logs/tail`,
    appTail,
    limit("logtail", "user"),
    input("param", appParam),
    withTarget("app", (c, t) => tailStart(c, t)),
  )
  .get(
    `${A}/logs/tail/:id/stream`,
    appTail,
    input("param", appReqParam),
    withTarget("app", (c, t) => tailStream(c, t, idOf(c))),
  )
  .delete(
    `${A}/logs/tail/:id`,
    appTail,
    input("param", appReqParam),
    withTarget("app", (c, t) => tailEnd(c, t, idOf(c))),
  )
  .get(
    `${A}/crashes`,
    metricsView,
    input("param", appParam),
    input("query", crashQuery),
    withTarget("app", (c, t) => crashes(c, t)),
  )
  // ---- databases
  .post(
    `${D}/logs/query`,
    dbLogs,
    limit("logsearch", "user"),
    tooBig,
    input("param", dbParam),
    parseJson,
    bodyInput(logsBody),
    withTarget("database", (c, t) => logsQuery(c, t, json<z.infer<typeof logsBody>>(c))),
  )
  .get(
    `${D}/logs/query/:id`,
    dbLogs,
    input("param", dbReqParam),
    withTarget("database", (c, t) => pollQuery(c, t, idOf(c), "logs")),
  )
  .delete(
    `${D}/logs/query/:id`,
    dbLogs,
    input("param", dbReqParam),
    withTarget("database", (c, t) => cancelQuery(c, t, idOf(c), "logs")),
  )
  .post(
    `${D}/metrics/query`,
    metricsView,
    tooBig,
    input("param", dbParam),
    parseJson,
    bodyInput(metricsBody),
    withTarget("database", (c, t) => metricsQuery(c, t, json<z.infer<typeof metricsBody>>(c))),
  )
  .get(
    `${D}/metrics/query/:id`,
    metricsView,
    input("param", dbReqParam),
    withTarget("database", (c, t) => pollQuery(c, t, idOf(c), "metrics")),
  )
  .delete(
    `${D}/metrics/query/:id`,
    metricsView,
    input("param", dbReqParam),
    withTarget("database", (c, t) => cancelQuery(c, t, idOf(c), "metrics")),
  )
  .post(
    `${D}/logs/tail`,
    dbTail,
    limit("logtail", "user"),
    input("param", dbParam),
    withTarget("database", (c, t) => tailStart(c, t)),
  )
  .get(
    `${D}/logs/tail/:id/stream`,
    dbTail,
    input("param", dbReqParam),
    withTarget("database", (c, t) => tailStream(c, t, idOf(c))),
  )
  .delete(
    `${D}/logs/tail/:id`,
    dbTail,
    input("param", dbReqParam),
    withTarget("database", (c, t) => tailEnd(c, t, idOf(c))),
  )
  .get(
    `${D}/crashes`,
    metricsView,
    input("param", dbParam),
    input("query", crashQuery),
    withTarget("database", (c, t) => crashes(c, t)),
  )
  // Every error from this group is a fixed code: no message, stack, line or search text.
  .onError((err, c) => {
    c.header("Cache-Control", "no-store");
    if (err instanceof ApiError) return c.json({ error: err.code, ...err.extra }, err.status);
    if (err instanceof HTTPException) {
      return err.status === 413
        ? c.json({ error: "too_large" as const }, 413)
        : c.json({ error: "bad_request" as const }, 400);
    }
    console.error("obs: internal error", err instanceof Error ? err.name : "unknown");
    return c.json({ error: "internal" as const }, 500);
  });
