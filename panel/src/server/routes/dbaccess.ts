import { and, desc, eq, gt, inArray, ne, sql } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import {
  DbAccessLocalPortPostgres,
  DbAccessLocalPortRedis,
  type DbLoginPayload,
  type DbWindowPayload,
} from "../../shared/contracts";
import { audit } from "../audit";
import { databases, db, dbAccessWindows, dbLogins, jobs, type Tx, users } from "../db";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { allowed, MIN_ROLE } from "../permissions";
import { limit } from "../ratelimit";
import { ApiError } from "../rules";
import { currentAgentKey } from "./agentkey";
import { databaseSlug } from "./databases";

// Personal logins and access windows. Every handler
// starts with requireCan(), scopes the database to the project (another
// project's database is 404), selects explicit columns and writes its audit row
// in the same transaction. The panel only inserts rows and queues jobs. No
// response, log line, audit row or error body ever carries a password or a
// verifier: the sealed verifier is written to db_logins and never selected.

// ---- response shapes (the API contract) --------------------------------
// Snake_case. No type has a password or verifier field.

export type AccessLoginView = {
  id: string;
  status: "pending" | "ready" | "failed" | "revoked";
  access: "read" | "write";
  role_name: string; // ix_<12 hex>: the user name to type into the desktop tool
  password_changed_at: string; // ISO time
  error: string | null; // a fixed code written by the agent, set when status is "failed"
  user?: string; // GitHub login of the owner of the login (manager lists only)
  user_id?: string; // for DELETE ?user= (manager list only, never in a person's own view)
};

export type AccessWindowView = {
  id: string;
  login_id: string;
  status: "requested" | "open" | "failed" | "closed";
  access: "read" | "write";
  role_name: string;
  expires_at: string;
  opened_at: string | null;
  closed_at: string | null;
  closed_reason: string | null;
  error: string | null;
  user?: string; // manager lists only
};

// Everything the desktop tool needs that is not secret. The password is the one
// the browser generated and showed once; it is never sent back.
export type AccessConnect = {
  kind: "postgres" | "redis";
  host: string; // gateway host, dbg-<10 hex>.<suffix>
  local_port_hint: number; // 15432 (Postgres) or 16379 (Redis)
  username: string; // the role_name
  database: string | null; // "app" for Postgres, null for Redis
};

export type AccessState = {
  // The signed-in user's own panel email (trimmed, lower-cased): the address to
  // type into Cloudflare's one-time-code page.
  email: string;
  kind: "postgres" | "redis";
  // false until the operator turns desktop access on; then host is null and the
  // write routes answer 503 { error: "not_configured" }.
  desktop_configured: boolean;
  host: string | null;
  local_port_hint: number;
  login: AccessLoginView | null; // my live (not revoked) login
  window: AccessWindowView | null; // my requested or open window, or one that failed to open in the last hour
  // Owners and platform admins (database.access_manage) only; null for everyone else.
  all: { logins: AccessLoginView[]; windows: AccessWindowView[] } | null;
};

// PUT .../access/login. Never echoes the verifier.
export type AccessLoginResult = { login: AccessLoginView };

// POST .../access/windows (the window just requested, status "requested").
export type AccessWindowOpened = {
  id: string;
  status: "requested" | "open" | "failed" | "closed";
  role_name: string;
  host: string;
  local_port_hint: number;
  expires_at: string;
  connect: AccessConnect;
};

// GET .../access/windows/:wid
export type AccessWindowResult = { window: AccessWindowView };

// DELETE .../access/windows/:wid and DELETE .../access/login: accepted, the agent does the work.
export type AccessAccepted = { ok: true };

export type AgentKeyResult = { keyId: string; publicKey: string }; // publicKey: base64, 32 bytes

// ---- input ---------------------------------------------------------------------------

const dbParam = z.object({ slug: z.string(), db: databaseSlug });
const windowParam = dbParam.extend({ wid: z.uuid() });

// A libsodium sealed box adds 48 bytes to its plaintext. The plaintext is a
// SCRAM-SHA-256 verifier (about 120 characters) or a SHA-256 hex digest (64).
// The panel cannot open the box, so this only rules out junk: strict base64 of
// a plausible length.
const SEAL_OVERHEAD = 48;
const MIN_SEALED = SEAL_OVERHEAD + 64;
const MAX_SEALED = SEAL_OVERHEAD + 512;
function sealedBytes(b64: string): Buffer | null {
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(b64) || b64.length % 4 !== 0) return null;
  const buf = Buffer.from(b64, "base64");
  if (buf.toString("base64") !== b64) return null;
  return buf.length >= MIN_SEALED && buf.length <= MAX_SEALED ? buf : null;
}

export const loginInput = z.object({
  access: z.enum(["read", "write"]),
  // base64 sealed box made in the browser.
  sealed_verifier: z
    .string()
    .min(1)
    .max(4096)
    .refine((s) => sealedBytes(s) !== null, "Not a sealed box"),
  // Optional: the key id the browser sealed to. Refused if the agent has since
  // rotated its key, so the browser can seal again.
  key_id: z.string().min(1).max(64).optional(),
});
export const windowInput = z.object({
  ttl_minutes: z.number().int().min(15).max(1440).default(60),
});
const removeQuery = z.object({ user: z.uuid().optional() });

const tooBig = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// ---- configuration ----------------------------------------------------------------
// The ACCESS_* values live in the agent's environment only. The panel gets one
// non-secret value, DESKTOP_ACCESS_HOST_SUFFIX (the domain gateway hosts live
// under: the agent's DBGATE_HOST_SUFFIX), and desktop access counts as
// configured only when it is set. Same idea as CF_CONFIGURED.
const SUFFIX_RE = /^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$/;
export function hostSuffix(): string | null {
  const v = (process.env.DESKTOP_ACCESS_HOST_SUFFIX ?? "").trim().toLowerCase();
  return SUFFIX_RE.test(v) ? v : null;
}
const gatewayHost = (label: string) => {
  const suffix = hostSuffix();
  return suffix ? `${label}.${suffix}` : null;
};
const portFor = (kind: string) =>
  kind === "redis" ? DbAccessLocalPortRedis : DbAccessLocalPortPostgres;

// ---- helpers ------------------------------------------------------------------------

type Q = Tx | ReturnType<typeof db>;
type Kind = "postgres" | "redis";

async function findDatabase(q: Q, projectId: string, slug: string, lock = false) {
  const query = q
    .select({
      id: databases.id,
      kind: databases.kind,
      status: databases.status,
      gatewayLabel: databases.gatewayLabel,
    })
    .from(databases)
    .where(and(eq(databases.projectId, projectId), eq(databases.slug, slug)));
  const [row] = await (lock ? query.for("update") : query);
  if (!row) throw new ApiError(404, "not_found");
  return { ...row, kind: row.kind as Kind };
}

const iso = (d: Date | null) => (d ? d.toISOString() : null);

// Never sealedVerifier or keyId.
const loginCols = {
  id: dbLogins.id,
  userId: dbLogins.userId,
  status: dbLogins.status,
  access: dbLogins.access,
  roleName: dbLogins.roleName,
  passwordChangedAt: dbLogins.passwordChangedAt,
  error: dbLogins.error,
  user: users.login,
};
type LoginRow = {
  id: string;
  userId: string;
  status: string;
  access: string;
  roleName: string;
  passwordChangedAt: Date;
  error: string | null;
  user: string | null;
};
const presentLogin = (r: LoginRow, withUser: boolean): AccessLoginView => ({
  id: r.id,
  status: r.status as AccessLoginView["status"],
  access: r.access as AccessLoginView["access"],
  role_name: r.roleName,
  password_changed_at: r.passwordChangedAt.toISOString(),
  error: r.error,
  ...(withUser ? { user: r.user ?? "", user_id: r.userId } : {}),
});

const windowCols = {
  id: dbAccessWindows.id,
  loginId: dbAccessWindows.loginId,
  userId: dbLogins.userId,
  status: dbAccessWindows.status,
  access: dbLogins.access,
  roleName: dbLogins.roleName,
  expiresAt: dbAccessWindows.expiresAt,
  openedAt: dbAccessWindows.openedAt,
  closedAt: dbAccessWindows.closedAt,
  closedReason: dbAccessWindows.closedReason,
  error: dbAccessWindows.error,
  user: users.login,
};
type WindowRow = {
  id: string;
  loginId: string;
  userId: string;
  status: string;
  access: string;
  roleName: string;
  expiresAt: Date;
  openedAt: Date | null;
  closedAt: Date | null;
  closedReason: string | null;
  error: string | null;
  user: string | null;
};
const presentWindow = (r: WindowRow, withUser: boolean): AccessWindowView => ({
  id: r.id,
  login_id: r.loginId,
  status: r.status as AccessWindowView["status"],
  access: r.access as AccessWindowView["access"],
  role_name: r.roleName,
  expires_at: r.expiresAt.toISOString(),
  opened_at: iso(r.openedAt),
  closed_at: iso(r.closedAt),
  closed_reason: r.closedReason,
  error: r.error,
  ...(withUser ? { user: r.user ?? "" } : {}),
});

const loginsOf = (q: Q, databaseId: string) =>
  q
    .select(loginCols)
    .from(dbLogins)
    .innerJoin(users, eq(users.id, dbLogins.userId))
    .where(and(eq(dbLogins.databaseId, databaseId), ne(dbLogins.status, "revoked")))
    .orderBy(dbLogins.createdAt);

const liveWindowsOf = (q: Q, databaseId: string) =>
  q
    .select(windowCols)
    .from(dbAccessWindows)
    .innerJoin(dbLogins, eq(dbLogins.id, dbAccessWindows.loginId))
    .innerJoin(users, eq(users.id, dbLogins.userId))
    .where(
      and(
        eq(dbAccessWindows.databaseId, databaseId),
        inArray(dbAccessWindows.status, ["requested", "open"]),
      ),
    )
    .orderBy(desc(dbAccessWindows.createdAt));

// My newest window of the last hour, if it failed to open. The Connect tab shows
// it as an error with a retry (a failed window is not live, so it is not in
// liveWindowsOf). It has opened_at set: only its status says it never opened.
const lastFailedWindowOf = async (q: Q, databaseId: string, userId: string) => {
  const [r] = await q
    .select(windowCols)
    .from(dbAccessWindows)
    .innerJoin(dbLogins, eq(dbLogins.id, dbAccessWindows.loginId))
    .innerJoin(users, eq(users.id, dbLogins.userId))
    .where(
      and(
        eq(dbAccessWindows.databaseId, databaseId),
        eq(dbLogins.userId, userId),
        gt(dbAccessWindows.createdAt, new Date(Date.now() - 3_600_000)),
      ),
    )
    .orderBy(desc(dbAccessWindows.createdAt))
    .limit(1);
  return r?.status === "failed" ? r : undefined;
};

function needs(action: "database.access_manage" | "database.connect_write") {
  return new ApiError(403, "forbidden", { needs: MIN_ROLE[action] });
}

// Desktop access matches the user's panel email against the Cloudflare Access
// email. Go and JavaScript lower-case some non-ASCII letters to ASCII ones (U+0130
// to "i"), which would let another address match, so only plain ASCII is
// accepted, checked BEFORE lower-casing. The agent and the gateway refuse the
// same addresses.
export const isPlainAsciiEmail = (e: string) => /^[\x21-\x7e]+$/.test(e.trim());

async function requireAsciiEmail(q: Q, userId: string) {
  const [me] = await q.select({ email: users.email }).from(users).where(eq(users.id, userId));
  if (!isPlainAsciiEmail(me?.email ?? "")) throw new ApiError(409, "email_not_supported");
}

// Queued work for one login that has not started: the agent reads the login or
// window fresh when it runs, so a second job for the same thing only adds load.
async function reuseQueuedLoginJob(tx: Tx, loginId: string): Promise<boolean> {
  const rows = await tx
    .select({ id: jobs.id })
    .from(jobs)
    .where(
      and(
        eq(jobs.type, "db_access_login"),
        eq(jobs.status, "queued"),
        sql`${jobs.payload}->>'login_id' = ${loginId}`,
      ),
    )
    .limit(1)
    .for("update", { skipLocked: true });
  const first = rows[0];
  if (!first) return false;
  // A job that waited behind earlier failures starts afresh: its attempts and its
  // back-off are those of the request that queued it, not of this one.
  await tx
    .update(jobs)
    .set({ attempts: 0, runAfter: new Date(), updatedAt: new Date() })
    .where(and(eq(jobs.id, first.id), eq(jobs.status, "queued")));
  return true;
}

// Queue a job unless the same one is already waiting (same type, same value of
// one payload field); then that one starts afresh instead. A close or a removal
// is never refused for being repeated: the repeat is merged into the first, which
// is the whole limit on these routes, so the first request always gets through.
async function queueOnce(
  tx: Tx,
  type: "db_access_close" | "db_access_remove",
  field: "window_id" | "login_id",
  value: string,
  projectId: string,
  userId: string,
) {
  const [waiting] = await tx
    .select({ id: jobs.id })
    .from(jobs)
    .where(
      and(
        eq(jobs.type, type),
        eq(jobs.status, "queued"),
        sql`${jobs.payload}->>${sql.raw(`'${field}'`)} = ${value}`,
      ),
    )
    .limit(1)
    .for("update", { skipLocked: true });
  if (waiting) {
    await tx
      .update(jobs)
      .set({ attempts: 0, runAfter: new Date(), updatedAt: new Date() })
      .where(and(eq(jobs.id, waiting.id), eq(jobs.status, "queued")));
    return;
  }
  const payload = field === "window_id" ? { window_id: value } : { login_id: value };
  await queueJob(tx, type, projectId, userId, payload);
}

// A queued db_access_open of an earlier window of this login is pointed at the
// new window instead of queueing another job. Returns whether it did.
async function repointQueuedOpen(tx: Tx, loginId: string, windowId: string): Promise<boolean> {
  const [cand] = await tx
    .select({ id: jobs.id })
    .from(jobs)
    .innerJoin(dbAccessWindows, sql`${dbAccessWindows.id}::text = ${jobs.payload}->>'window_id'`)
    .where(
      and(
        eq(jobs.type, "db_access_open"),
        eq(jobs.status, "queued"),
        eq(dbAccessWindows.loginId, loginId),
      ),
    )
    .orderBy(jobs.id)
    .limit(1)
    .for("update", { of: jobs, skipLocked: true });
  if (!cand) return false;
  const payload: DbWindowPayload = { window_id: windowId };
  const done = await tx
    .update(jobs)
    .set({ payload, attempts: 0, runAfter: new Date(), updatedAt: new Date() })
    .where(and(eq(jobs.id, cand.id), eq(jobs.status, "queued")))
    .returning({ id: jobs.id });
  return done.length > 0;
}

function requireConfigured() {
  if (!hostSuffix()) throw new ApiError(503, "not_configured");
}

async function queueJob(
  tx: Tx,
  type: "db_access_login" | "db_access_open" | "db_access_close" | "db_access_remove",
  projectId: string,
  userId: string,
  payload: DbLoginPayload | DbWindowPayload,
) {
  await tx.insert(jobs).values({ type, payload, projectId, requestedBy: userId });
}

// A removal that is queued or running for this login: nothing may be set up on it meanwhile.
async function removalPending(tx: Tx, loginId: string): Promise<boolean> {
  const rows = await tx
    .select({ id: jobs.id })
    .from(jobs)
    .where(
      and(
        eq(jobs.type, "db_access_remove"),
        inArray(jobs.status, ["queued", "running"]),
        sql`${jobs.payload}->>'login_id' = ${loginId}`,
      ),
    )
    .limit(1);
  return rows.length > 0;
}

type Ctx = {
  get(k: "user"): { isPlatformAdmin: boolean };
  get(k: "role"): Parameters<typeof allowed>[0];
};
const mayManage = (c: Ctx) =>
  allowed(c.get("role"), c.get("user").isPlatformAdmin, "database.access_manage");

export const dbAccessRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/databases/:db/access",
    requireCan("database.connect_read"),
    input("param", dbParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const manage = mayManage(c);
      const d = await findDatabase(db(), project.id, c.req.valid("param").db);
      const [me] = await db()
        .select({ email: users.email })
        .from(users)
        .where(eq(users.id, user.id));
      const logins = await loginsOf(db(), d.id);
      const windows = await liveWindowsOf(db(), d.id);
      const mine = logins.find((l) => l.userId === user.id);
      const myWindow =
        windows.find((w) => w.userId === user.id) ??
        (await lastFailedWindowOf(db(), d.id, user.id));
      const body: AccessState = {
        email: (me?.email ?? "").trim().toLowerCase(),
        kind: d.kind,
        desktop_configured: hostSuffix() !== null,
        host: gatewayHost(d.gatewayLabel),
        local_port_hint: portFor(d.kind),
        login: mine ? presentLogin(mine, false) : null,
        window: myWindow ? presentWindow(myWindow, false) : null,
        all: manage
          ? {
              logins: logins.map((l) => presentLogin(l, true)),
              windows: windows.map((w) => presentWindow(w, true)),
            }
          : null,
      };
      return c.json(body);
    },
  )
  // The handler also needs database.connect_write when access is "write", for a
  // new login and for an upgrade alike.
  .put(
    "/projects/:slug/databases/:db/access/login",
    requireCan("database.connect_read"),
    limit("access-login", "user"),
    tooBig,
    input("param", dbParam),
    input("json", loginInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");
      if (
        body.access === "write" &&
        !allowed(c.get("role"), user.isPlatformAdmin, "database.connect_write")
      ) {
        throw needs("database.connect_write");
      }
      requireConfigured();
      await requireAsciiEmail(db(), user.id);
      const key = await currentAgentKey();
      if (!key) throw new ApiError(503, "agent_key_missing");
      if (body.key_id !== undefined && body.key_id !== key.keyId) {
        throw new ApiError(409, "key_changed");
      }
      const verifier = sealedBytes(body.sealed_verifier) as Buffer;
      const slug = c.req.valid("param").db;
      const login = await db().transaction(async (tx) => {
        // One lock per database serialises every access change on it.
        const d = await findDatabase(tx, project.id, slug, true);
        if (d.status !== "ready") throw new ApiError(409, "not_ready");
        const [existing] = await tx
          .select({ id: dbLogins.id, status: dbLogins.status })
          .from(dbLogins)
          .where(
            and(
              eq(dbLogins.databaseId, d.id),
              eq(dbLogins.userId, user.id),
              ne(dbLogins.status, "revoked"),
            ),
          )
          .for("update");
        if (existing && (await removalPending(tx, existing.id))) {
          throw new ApiError(409, "removing");
        }
        let id: string;
        if (existing) {
          await tx
            .update(dbLogins)
            .set({
              access: body.access,
              status: "pending",
              error: null,
              sealedVerifier: verifier,
              keyId: key.keyId,
              passwordChangedAt: sql`now()`,
            })
            .where(eq(dbLogins.id, existing.id));
          id = existing.id;
        } else {
          const [row] = await tx
            .insert(dbLogins)
            .values({
              databaseId: d.id,
              projectId: project.id,
              userId: user.id,
              access: body.access,
              // The LAST 12 hex digits: the first 12 of a uuidv7 are a timestamp.
              roleName: `ix_${user.id.replaceAll("-", "").slice(-12)}`,
              sealedVerifier: verifier,
              keyId: key.keyId,
            })
            .returning({ id: dbLogins.id });
          if (!row) throw new ApiError(409, "conflict");
          id = row.id;
        }
        // A set-up that has not started reads the row when it runs, so it already
        // sees this verifier and level: no second job.
        const waiting = existing?.status === "pending" && (await reuseQueuedLoginJob(tx, id));
        if (!waiting) {
          await queueJob(tx, "db_access_login", project.id, user.id, { login_id: id });
        }
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.access.login_requested",
          target: slug,
          metadata: { login_id: id, access: body.access, replaced: !!existing },
        });
        const out = (await loginsOf(tx, d.id)).find((l) => l.id === id);
        if (!out) throw new ApiError(409, "conflict");
        return out;
      });
      const result: AccessLoginResult = { login: presentLogin(login, false) };
      return c.json(result);
    },
  )
  .delete(
    "/projects/:slug/databases/:db/access/login",
    requireCan("database.connect_read"),
    input("param", dbParam),
    input("query", removeQuery),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const target = c.req.valid("query").user ?? user.id;
      if (target !== user.id && !mayManage(c)) throw needs("database.access_manage");
      const slug = c.req.valid("param").db;
      await db().transaction(async (tx) => {
        const d = await findDatabase(tx, project.id, slug, true);
        const [row] = await tx
          .select({ id: dbLogins.id, roleName: dbLogins.roleName })
          .from(dbLogins)
          .where(
            and(
              eq(dbLogins.databaseId, d.id),
              eq(dbLogins.userId, target),
              ne(dbLogins.status, "revoked"),
            ),
          );
        if (!row) throw new ApiError(404, "not_found");
        await queueOnce(tx, "db_access_remove", "login_id", row.id, project.id, user.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.access.login_remove_requested",
          target: slug,
          metadata: {
            login_id: row.id,
            role_name: row.roleName,
            by: target === user.id ? "user" : "admin",
          },
        });
      });
      const out: AccessAccepted = { ok: true };
      return c.json(out, 202);
    },
  )
  .post(
    "/projects/:slug/databases/:db/access/windows",
    requireCan("database.connect_read"),
    limit("access-window", "user"),
    tooBig,
    input("param", dbParam),
    input("json", windowInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const ttl = c.req.valid("json").ttl_minutes;
      requireConfigured();
      await requireAsciiEmail(db(), user.id);
      const slug = c.req.valid("param").db;
      const opened = await db().transaction(async (tx) => {
        const d = await findDatabase(tx, project.id, slug, true);
        if (d.status !== "ready") throw new ApiError(409, "not_ready");
        const [login] = await tx
          .select({
            id: dbLogins.id,
            status: dbLogins.status,
            access: dbLogins.access,
            roleName: dbLogins.roleName,
          })
          .from(dbLogins)
          .where(
            and(
              eq(dbLogins.databaseId, d.id),
              eq(dbLogins.userId, user.id),
              ne(dbLogins.status, "revoked"),
            ),
          )
          .for("update");
        if (login?.status !== "ready") throw new ApiError(409, "login_not_ready");
        // The level is read from the login row, and the role is checked against it now.
        if (
          login.access === "write" &&
          !allowed(c.get("role"), user.isPlatformAdmin, "database.connect_write")
        ) {
          throw needs("database.connect_write");
        }
        if (await removalPending(tx, login.id)) throw new ApiError(409, "removing");
        // A new window replaces the old one (the database lock makes this one at a time).
        await tx
          .update(dbAccessWindows)
          .set({
            status: "closed",
            closedAt: sql`now()`,
            closedReason: "replaced",
            closedBy: user.id,
          })
          .where(
            and(
              eq(dbAccessWindows.loginId, login.id),
              inArray(dbAccessWindows.status, ["requested", "open"]),
            ),
          );
        const [w] = await tx
          .insert(dbAccessWindows)
          .values({
            loginId: login.id,
            databaseId: d.id,
            expiresAt: sql`now() + make_interval(mins => ${ttl})`,
          })
          .returning({
            id: dbAccessWindows.id,
            status: dbAccessWindows.status,
            expiresAt: dbAccessWindows.expiresAt,
          });
        if (!w) throw new ApiError(409, "conflict");
        if (!(await repointQueuedOpen(tx, login.id, w.id))) {
          await queueJob(tx, "db_access_open", project.id, user.id, { window_id: w.id });
        }
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.access.window_requested",
          target: slug,
          metadata: {
            login_id: login.id,
            window_id: w.id,
            access: login.access,
            ttl_minutes: ttl,
            role_name: login.roleName,
          },
        });
        return { w, login, d };
      });
      const host = gatewayHost(opened.d.gatewayLabel) as string;
      const port = portFor(opened.d.kind);
      const out: AccessWindowOpened = {
        id: opened.w.id,
        status: opened.w.status as AccessWindowOpened["status"],
        role_name: opened.login.roleName,
        host,
        local_port_hint: port,
        expires_at: opened.w.expiresAt.toISOString(),
        connect: {
          kind: opened.d.kind,
          host,
          local_port_hint: port,
          username: opened.login.roleName,
          database: opened.d.kind === "postgres" ? "app" : null,
        },
      };
      return c.json(out, 201);
    },
  )
  .get(
    "/projects/:slug/databases/:db/access/windows/:wid",
    requireCan("database.connect_read"),
    input("param", windowParam),
    async (c) => {
      const user = c.get("user");
      const p = c.req.valid("param");
      const d = await findDatabase(db(), c.get("project").id, p.db);
      const [w] = await db()
        .select(windowCols)
        .from(dbAccessWindows)
        .innerJoin(dbLogins, eq(dbLogins.id, dbAccessWindows.loginId))
        .innerJoin(users, eq(users.id, dbLogins.userId))
        .where(and(eq(dbAccessWindows.id, p.wid), eq(dbAccessWindows.databaseId, d.id)));
      // Someone else's window is 404 unless you manage the database's access.
      if (!w || (w.userId !== user.id && !mayManage(c))) throw new ApiError(404, "not_found");
      const out: AccessWindowResult = { window: presentWindow(w, w.userId !== user.id) };
      return c.json(out);
    },
  )
  .delete(
    "/projects/:slug/databases/:db/access/windows/:wid",
    requireCan("database.connect_read"),
    input("param", windowParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      await db().transaction(async (tx) => {
        const d = await findDatabase(tx, project.id, p.db, true);
        const [w] = await tx
          .select({
            id: dbAccessWindows.id,
            status: dbAccessWindows.status,
            userId: dbLogins.userId,
            access: dbLogins.access,
            roleName: dbLogins.roleName,
          })
          .from(dbAccessWindows)
          .innerJoin(dbLogins, eq(dbLogins.id, dbAccessWindows.loginId))
          .where(and(eq(dbAccessWindows.id, p.wid), eq(dbAccessWindows.databaseId, d.id)));
        if (!w || (w.userId !== user.id && !mayManage(c))) throw new ApiError(404, "not_found");
        // The agent does the closing (and records the reason); a finished window needs nothing.
        if (w.status === "closed" || w.status === "failed") return;
        await queueOnce(tx, "db_access_close", "window_id", w.id, project.id, user.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.access.window_close_requested",
          target: p.db,
          metadata: {
            window_id: w.id,
            access: w.access,
            role_name: w.roleName,
            by: w.userId === user.id ? "user" : "admin",
          },
        });
      });
      const out: AccessAccepted = { ok: true };
      return c.json(out, 202);
    },
  );
