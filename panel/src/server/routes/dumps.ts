import { createHash, randomBytes, timingSafeEqual } from "node:crypto";
import { and, eq, sql } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import type { DbDumpInput, DbDumpPayload } from "../../shared/contracts";
import { audit } from "../audit";
import { databases, db, dbDumpChunks, dbDumps, jobs } from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan } from "../middleware";
import { limit } from "../ratelimit";
import { ApiError } from "../rules";
import { seal } from "../seal";
import { databaseSlug } from "./databases";
import {
  dropDumpKey,
  hasDumpKey,
  heldDumpKeyCount,
  MAX_DUMP_KEYS,
  newDumpKey,
  openChunk,
} from "./dumpkeys";

// SQL dump download.
//
// How the bytes travel: the panel never touches
// Docker or the database server. POST queues a `db_dump` job. The agent runs
// pg_dump in a helper, cuts the gzip output into 1 MiB chunks, seals each chunk to
// a per-dump PUBLIC key made here and stores it in db_dump_chunks. The private key
// stays in this process's memory (dumpkeys.ts). When the dump is ready, ONE request
// to /file with the one-time token reads the chunks in order, opens each with that
// key, writes it to the browser and deletes the row, so two chunks are in memory
// at most. The panel therefore does see the plaintext of a dump while it streams
// it, exactly as it already sees query results; what is stored is ciphertext only.
//
// Rules this file keeps:
// - requireCan("database.dump") first on every handler, a rate limit group each,
//   audit rows written in the same transaction as the state change they record.
// - The token is shown once (the POST response), stored only as a sha256, compared
//   in constant time, and never logged (the request log never holds a query string).
// - One time: the move ready -> downloading is a single UPDATE ... WHERE
//   status = 'ready' RETURNING. A replay, a second tab or a retry gets 410.
// - Every error body is a fixed code: no SQL, no table name, no agent text.

const dbParam = z.object({ slug: z.string(), db: databaseSlug });
const dumpParam = dbParam.extend({ id: z.uuid() });
const TOKEN = /^[A-Za-z0-9_-]{43}$/;

// A download that has started may take this long before the sweeper ends it.
const DOWNLOAD_WINDOW_MIN = 30;

const sha256 = (s: string) => createHash("sha256").update(s).digest();

// Fixed text for the codes the agent records (contracts BackupErr*). Anything else
// is shown as "failed".
const AGENT_CODES = new Set([
  "too_large",
  "rls_forced",
  "db_unavailable",
  "timeout",
  "dump_failed",
  "forbidden",
  "interrupted",
  "internal",
  "not_configured",
  "bad_request",
  "db_unreachable",
]);

export type DumpView = {
  id: string;
  status: "queued" | "running" | "ready" | "downloading" | "done" | "failed" | "expired";
  // Only when ready.
  expiresAt: string | null;
  bytes: number | null;
  // A fixed code when failed or expired.
  errorCode: string | null;
};

type Row = typeof dbDumps.$inferSelect;

function view(r: Pick<Row, "id" | "status" | "expiresAt" | "bytes" | "errorCode">): DumpView {
  const ready = r.status === "ready";
  return {
    id: r.id,
    status: r.status as DumpView["status"],
    expiresAt: ready && r.expiresAt ? r.expiresAt.toISOString() : null,
    bytes: ready ? r.bytes : null,
    errorCode:
      r.errorCode && AGENT_CODES.has(r.errorCode) ? r.errorCode : r.errorCode ? "failed" : null,
  };
}

async function databaseOf(projectId: string, slug: string) {
  const [d] = await db()
    .select({ id: databases.id, kind: databases.kind, status: databases.status })
    .from(databases)
    .where(and(eq(databases.projectId, projectId), eq(databases.slug, slug)));
  return d ?? null;
}

// The requester's own dump in this project and database. Anything else is "not found".
async function mine(projectId: string, databaseId: string, userId: string, id: string) {
  const [r] = await db()
    .select()
    .from(dbDumps)
    .where(
      and(
        eq(dbDumps.id, id),
        eq(dbDumps.projectId, projectId),
        eq(dbDumps.databaseId, databaseId),
        eq(dbDumps.userId, userId),
      ),
    );
  return r ?? null;
}

// Ends a dump that can no longer be read (no key: the panel restarted) and removes
// whatever the agent stored for it.
async function expireUnreadable(id: string, code: string) {
  await db().transaction(async (tx) => {
    await tx
      .update(dbDumps)
      .set({ status: "expired", errorCode: code, finishedAt: new Date(), sealedInput: null })
      .where(
        and(
          eq(dbDumps.id, id),
          sql`${dbDumps.status} in ('queued', 'running', 'ready', 'downloading')`,
        ),
      );
    await tx.delete(dbDumpChunks).where(eq(dbDumpChunks.dumpId, id));
  });
  dropDumpKey(id);
}

// At panel start: every key is gone, so no open dump can ever be read. They are
// ended here; the agent's sweeper deletes their chunks. Called once from main.ts.
export async function expireDumpsAfterRestart(): Promise<number> {
  const r = await db()
    .update(dbDumps)
    .set({
      status: "expired",
      errorCode: "panel_restarted",
      finishedAt: new Date(),
      sealedInput: null,
    })
    .where(sql`${dbDumps.status} in ('queued', 'running', 'ready', 'downloading')`)
    .returning({ id: dbDumps.id });
  return r.length;
}

const DUMPS = "/projects/:slug/databases/:db/dumps";

export const dumpRoutes = new Hono<Env>()
  // Ask for a dump. The one-time token is in this response and nowhere else.
  .post(
    DUMPS,
    requireCan("database.dump"),
    limit("dump", "user"),
    limit("dump-project", "project"),
    input("param", dbParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const slug = c.req.valid("param").db;
      const d = await databaseOf(project.id, slug);
      if (!d) throw new ApiError(404, "not_found");
      // A Redis database has no SQL dump.
      if (d.kind !== "postgres") throw new ApiError(400, "not_supported");
      if (d.status !== "ready") throw new ApiError(409, "db_unreachable");
      if (heldDumpKeyCount() >= MAX_DUMP_KEYS) throw new ApiError(503, "busy");

      const key = await newDumpKey();
      let sealed: Awaited<ReturnType<typeof seal>>;
      try {
        const body: DbDumpInput = { result_key: key.resultKey };
        sealed = await seal(JSON.stringify(body));
      } catch (e) {
        key.discard();
        if (e instanceof ApiError) throw new ApiError(503, "not_configured");
        throw e;
      }
      const token = randomBytes(32).toString("base64url");

      let heldId: string | undefined;
      try {
        const row = await db().transaction(async (tx) => {
          const [r] = await tx
            .insert(dbDumps)
            .values({
              projectId: project.id,
              databaseId: d.id,
              userId: user.id,
              sealedInput: Buffer.from(sealed.sealed),
              keyId: sealed.keyId,
              tokenHash: sha256(token),
            })
            .returning({ id: dbDumps.id });
          if (!r) throw new Error("insert");
          // Hold the key BEFORE the job exists: without it nobody could ever read the dump.
          if (!key.hold(r.id, user.id)) throw new ApiError(503, "busy");
          heldId = r.id;
          const payload: DbDumpPayload = { dump_id: r.id };
          await tx.insert(jobs).values({
            type: "db_dump",
            payload,
            projectId: project.id,
            requestedBy: user.id,
          });
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "database.dump_requested",
            target: slug,
            metadata: { databaseId: d.id, dumpId: r.id },
          });
          return r;
        });
        c.header("Cache-Control", "no-store");
        return c.json({ id: row.id, token, status: "queued" as const }, 202);
      } catch (e) {
        if (heldId) dropDumpKey(heldId);
        else key.discard();
        // One open dump per database: the partial unique index says so.
        if (isUniqueViolation(e)) throw new ApiError(409, "busy");
        throw e;
      }
    },
  )
  // Status. The link is built in the browser from the token the POST returned.
  .get(`${DUMPS}/:id`, requireCan("database.dump"), input("param", dumpParam), async (c) => {
    const user = c.get("user");
    const p = c.req.valid("param");
    const d = await databaseOf(c.get("project").id, p.db);
    const r = d && (await mine(c.get("project").id, d.id, user.id, p.id));
    if (!r) throw new ApiError(404, "not_found");
    c.header("Cache-Control", "no-store");
    // A dump the panel can no longer open (it restarted, or the key aged out).
    if (
      (r.status === "ready" || r.status === "queued" || r.status === "running") &&
      !hasDumpKey(r.id, user.id)
    ) {
      await expireUnreadable(r.id, "panel_restarted");
      return c.json({
        ...view(r),
        status: "expired" as const,
        expiresAt: null,
        bytes: null,
        errorCode: "panel_restarted",
      });
    }
    if (r.status === "ready" && r.expiresAt && r.expiresAt.getTime() <= Date.now()) {
      // The agent's sweeper will mark it; do not offer a link that is already dead.
      return c.json({ ...view(r), status: "expired" as const, expiresAt: null, bytes: null });
    }
    if (r.status === "failed" || r.status === "expired" || r.status === "done") dropDumpKey(r.id);
    return c.json(view(r));
  })
  // The one download. Session AND database.dump AND the token.
  .get(
    `${DUMPS}/:id/file`,
    requireCan("database.dump"),
    limit("dump-file", "user"),
    input("param", dumpParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      // A token of the wrong shape is "not found", like a wrong one.
      const t = c.req.query("t") ?? "";
      if (!TOKEN.test(t)) throw new ApiError(404, "not_found");
      c.header("Cache-Control", "no-store");
      const d = await databaseOf(project.id, p.db);
      if (!d) throw new ApiError(404, "not_found");
      const r = await mine(project.id, d.id, user.id, p.id);
      if (!r?.tokenHash) throw new ApiError(404, "not_found");
      const given = sha256(t);
      if (given.length !== r.tokenHash.length || !timingSafeEqual(given, r.tokenHash)) {
        throw new ApiError(404, "not_found");
      }
      if (r.status === "queued" || r.status === "running") throw new ApiError(409, "not_ready");
      if (r.status !== "ready" || !r.expiresAt || r.expiresAt.getTime() <= Date.now()) {
        throw new ApiError(410, "gone");
      }
      if (!hasDumpKey(r.id, user.id)) {
        await expireUnreadable(r.id, "panel_restarted");
        throw new ApiError(410, "gone");
      }

      // The one-time guarantee: only one request can win this UPDATE.
      const won = await db().transaction(async (tx) => {
        const [w] = await tx
          .update(dbDumps)
          .set({
            status: "downloading",
            downloadedAt: new Date(),
            expiresAt: sql`now() + make_interval(mins => ${DOWNLOAD_WINDOW_MIN})`,
          })
          .where(
            and(
              eq(dbDumps.id, r.id),
              eq(dbDumps.status, "ready"),
              sql`${dbDumps.expiresAt} > now()`,
            ),
          )
          .returning({ chunks: dbDumps.chunkCount, bytes: dbDumps.bytes });
        if (!w) return null;
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "database.dump_download_started",
          target: p.db,
          metadata: { databaseId: d.id, dumpId: r.id, bytes: w.bytes },
        });
        return w;
      });
      if (!won || won.chunks === null || won.bytes === null) throw new ApiError(410, "gone");
      const total = won.chunks;
      const bytes = won.bytes;

      const stamp = new Date()
        .toISOString()
        .replace(/[-:]/g, "")
        .replace(/\.\d+Z$/, "Z");
      const headers = {
        "Content-Type": "application/gzip",
        "Content-Disposition": `attachment; filename="${p.db}-${stamp}.sql.gz"`,
        "Cache-Control": "no-store",
        "Content-Length": String(bytes),
      };

      let seq = 0;
      let sent = 0;
      let ended = false;
      // Ends the dump one way or the other, exactly once.
      const finish = async (ok: boolean) => {
        if (ended) return;
        ended = true;
        dropDumpKey(r.id);
        try {
          await db().transaction(async (tx) => {
            await tx.delete(dbDumpChunks).where(eq(dbDumpChunks.dumpId, r.id));
            await tx
              .update(dbDumps)
              .set(
                ok
                  ? { status: "done", finishedAt: new Date() }
                  : { status: "failed", errorCode: "interrupted", finishedAt: new Date() },
              )
              .where(and(eq(dbDumps.id, r.id), eq(dbDumps.status, "downloading")));
            if (ok) {
              await audit(tx, {
                actorId: user.id,
                projectId: project.id,
                action: "database.dump_downloaded",
                target: p.db,
                metadata: { databaseId: d.id, dumpId: r.id, bytes: sent, chunks: total },
              });
            }
          });
        } catch {
          // The agent's sweeper ends a dump that stays "downloading" past its window.
          console.error("dump: could not record the end of a download");
        }
      };

      // One chunk per pull: read and delete in one statement, open, hand over. With a
      // high-water mark of 1 the stream asks for the next only when the browser has
      // taken the last, so a slow reader holds the panel to about two chunks.
      const body = new ReadableStream<Uint8Array>(
        {
          async pull(controller) {
            try {
              if (seq >= total) {
                if (sent !== bytes) throw new Error("size");
                await finish(true);
                controller.close();
                return;
              }
              const [row] = await db()
                .delete(dbDumpChunks)
                .where(and(eq(dbDumpChunks.dumpId, r.id), eq(dbDumpChunks.seq, seq)))
                .returning({ sealedBody: dbDumpChunks.sealedBody });
              if (!row) throw new Error("missing");
              const plain = await openChunk(r.id, user.id, row.sealedBody);
              if (!plain) throw new Error("unreadable");
              seq++;
              sent += plain.length;
              controller.enqueue(plain);
            } catch {
              await finish(false);
              controller.error(new Error("dump download failed"));
            }
          },
          async cancel() {
            // The browser went away: the link is spent.
            await finish(false);
          },
        },
        new CountQueuingStrategy({ highWaterMark: 1 }),
      );
      return new Response(body, { status: 200, headers });
    },
  );
