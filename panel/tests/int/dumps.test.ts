import { createHash } from "node:crypto";
import { gunzipSync, gzipSync } from "node:zlib";
import { api } from "@server/app";
import { auditLog, databases, db, dbDumpChunks, dbDumps, jobs } from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import {
  expireDumpKey,
  forgetAllDumpKeys,
  hasDumpKey,
  heldDumpKeyCount,
} from "@server/routes/dumpkeys";
import { expireDumpsAfterRestart } from "@server/routes/dumps";
import { and, eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request, type TestUser } from "./helpers";

// The SQL dump download. A stand-in for the agent plays its part: it
// opens the sealed input with the agent key, seals chunks to the dump's public key
// and marks the dump ready. Everything else is the real route code and a real Postgres.

const h = vi.hoisted(() => ({ pub: null as Uint8Array | null }));
vi.mock("@server/seal", async () => {
  const { default: sodium } = await import("libsodium-wrappers");
  return {
    AGENT_KEY_NAME: "agent-secrets",
    resetKeyCache: () => {},
    seal: async (plain: string) => {
      await sodium.ready;
      if (!h.pub) throw new Error("no key");
      return { sealed: sodium.crypto_box_seal(plain, h.pub), keyId: "testkey1" };
    },
  };
});

let kp: { publicKey: Uint8Array; privateKey: Uint8Array };
beforeAll(async () => {
  await sodium.ready;
  kp = sodium.crypto_box_keypair();
});
beforeEach(() => {
  h.pub = kp.publicKey;
  forgetAllDumpKeys();
  resetRateLimits();
});

const made: string[] = [];
afterEach(async () => {
  if (made.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, made.splice(0)));
  vi.restoreAllMocks();
});

async function addDb(projectId: string, slug: string, kind: "postgres" | "redis" = "postgres") {
  const [row] = await db()
    .insert(databases)
    .values({
      projectId,
      slug,
      kind,
      version: kind === "postgres" ? "18" : "7",
      status: "ready",
      keyId: "testkey1",
      imageRef: "postgres@sha256:test",
      sealedPassword: Buffer.from("x"),
      sealedRoPassword: Buffer.from("x"),
      sealedRwPassword: Buffer.from("x"),
      sealedAdminPassword: Buffer.from("x"),
      memoryMb: 64,
      cpuMillis: 1000,
      diskQuotaMb: 128,
    })
    .returning({ id: databases.id });
  if (!row) throw new Error("db insert failed");
  made.push(row.id);
  return row.id;
}

async function fixture() {
  const owner = await makeUser();
  const admin = await makeUser();
  const admin2 = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const platform = await makeUser({ admin: true });
  const p = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [admin2, "admin"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  const other = await makeProject([[outsider, "owner"]]);
  const pgId = await addDb(p.id, "main");
  const redisId = await addDb(p.id, "cache", "redis");
  await addDb(other.id, "main");
  const base = `/api/projects/${p.slug}/databases/main/dumps`;
  return { owner, admin, admin2, dev, viewer, outsider, platform, p, other, pgId, redisId, base };
}
type Fx = Awaited<ReturnType<typeof fixture>>;

type Res = { status: number; json: Record<string, unknown>; bytes: Uint8Array; headers: Headers };
async function call(
  user: Pick<TestUser, "cookie"> | null,
  method: string,
  path: string,
  opts: { slowMs?: number } = {},
): Promise<Res> {
  const headers: Record<string, string> = { origin: process.env.BETTER_AUTH_URL ?? "" };
  if (user?.cookie) headers.cookie = user.cookie;
  const res = await api.request(path, { method, headers });
  // Read the body as a stream, optionally slowly, like a slow browser.
  const parts: Uint8Array[] = [];
  const reader = res.body?.getReader();
  while (reader) {
    const { done, value } = await reader.read();
    if (done) break;
    parts.push(value);
    if (opts.slowMs) await new Promise((r) => setTimeout(r, opts.slowMs));
  }
  const bytes = Buffer.concat(parts);
  let json: Record<string, unknown> = {};
  try {
    json = bytes.length ? JSON.parse(bytes.toString("utf8")) : {};
  } catch {
    // a file, not JSON
  }
  return { status: res.status, json, bytes, headers: res.headers };
}

async function ask(fx: Fx, user: TestUser = fx.admin) {
  const r = await call(user, "POST", fx.base);
  return r;
}

// The agent: opens the request's sealed key and stores chunks sealed to it.
async function agentMakesDump(id: string, plain: Uint8Array[], opts: { ttlMs?: number } = {}) {
  await sodium.ready;
  const [d] = await db().select().from(dbDumps).where(eq(dbDumps.id, id));
  if (!d?.sealedInput) throw new Error("no sealed input");
  const input = JSON.parse(
    sodium.to_string(sodium.crypto_box_seal_open(d.sealedInput, kp.publicKey, kp.privateKey)),
  ) as { result_key: string };
  const pub = sodium.from_base64(input.result_key, sodium.base64_variants.ORIGINAL);
  await db()
    .update(dbDumps)
    .set({ status: "running", sealedInput: null })
    .where(eq(dbDumps.id, id));
  for (const [seq, chunk] of plain.entries()) {
    await db()
      .insert(dbDumpChunks)
      .values({ dumpId: id, seq, sealedBody: Buffer.from(sodium.crypto_box_seal(chunk, pub)) });
  }
  const total = plain.reduce((n, c) => n + c.length, 0);
  await db()
    .update(dbDumps)
    .set({
      status: "ready",
      chunkCount: plain.length,
      bytes: total,
      expiresAt: new Date(Date.now() + (opts.ttlMs ?? 10 * 60_000)),
      finishedAt: new Date(),
    })
    .where(eq(dbDumps.id, id));
}

const chunksOf = async (id: string) =>
  (await db().select().from(dbDumpChunks).where(eq(dbDumpChunks.dumpId, id))).length;
const rowOf = async (id: string) => {
  const [r] = await db().select().from(dbDumps).where(eq(dbDumps.id, id));
  if (!r) throw new Error("no row");
  return r;
};
const fileUrl = (fx: Fx, id: string, token: string) => `${fx.base}/${id}/file?t=${token}`;

// A realistic file: gzip of some SQL, cut into awkward chunks.
function sampleDump(nChunks = 3) {
  const sql = `-- dump\nCREATE TABLE t (a int);\n${"INSERT INTO t VALUES (1);\n".repeat(50_000)}`;
  const gz = gzipSync(Buffer.from(sql), { level: 1 });
  const size = Math.ceil(gz.length / nChunks);
  const parts: Uint8Array[] = [];
  for (let i = 0; i < gz.length; i += size) parts.push(gz.subarray(i, i + size));
  return { sql, gz, parts };
}

describe("requesting a dump", () => {
  it("admin and owner may; developer and viewer get 403; outsiders get 404", async () => {
    const fx = await fixture();
    expect((await call(null, "POST", fx.base)).status).toBe(401);
    expect((await call(fx.outsider, "POST", fx.base)).status).toBe(404);
    expect((await call(fx.dev, "POST", fx.base)).status).toBe(403);
    expect((await call(fx.viewer, "POST", fx.base)).status).toBe(403);
    expect((await call(fx.dev, "GET", `${fx.base}/${crypto.randomUUID()}`)).status).toBe(403);
    expect(
      (await call(fx.dev, "GET", fileUrl(fx, crypto.randomUUID(), "A".repeat(43)))).status,
    ).toBe(403);
    // Nothing was queued by any of that.
    expect(await db().select().from(dbDumps).where(eq(dbDumps.projectId, fx.p.id))).toHaveLength(0);

    const ok = await ask(fx, fx.owner);
    expect(ok.status).toBe(202);
    expect(typeof ok.json.id).toBe("string");
    expect(String(ok.json.token)).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(ok.headers.get("cache-control")).toBe("no-store");
  });

  it("the actions list says who gets the button", async () => {
    const fx = await fixture();
    const can = async (u: TestUser) =>
      (
        (await request(u, "GET", `/api/projects/${fx.p.slug}/me`)).json.actions as string[]
      ).includes("database.dump");
    expect(await can(fx.owner)).toBe(true);
    expect(await can(fx.admin)).toBe(true);
    expect(await can(fx.dev)).toBe(false);
    expect(await can(fx.viewer)).toBe(false);
  });

  it("queues one job, stores only a hash of the token and writes the audit row", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    const row = await rowOf(id);
    expect(row.status).toBe("queued");
    expect(row.userId).toBe(fx.admin.id);
    expect(row.tokenHash?.toString("hex")).toBe(
      createHash("sha256").update(String(r.json.token)).digest("hex"),
    );
    expect(row.sealedInput?.length).toBeGreaterThan(48);
    const j = await db()
      .select()
      .from(jobs)
      .where(and(eq(jobs.type, "db_dump"), eq(jobs.projectId, fx.p.id)));
    expect(j).toHaveLength(1);
    expect(j[0]?.payload).toEqual({ dump_id: id });
    expect(j[0]?.requestedBy).toBe(fx.admin.id);
    expect(hasDumpKey(id, fx.admin.id)).toBe(true);
    const a = await db()
      .select()
      .from(auditLog)
      .where(eq(auditLog.action, "database.dump_requested"));
    const mine = a.filter((x) => x.projectId === fx.p.id);
    expect(mine).toHaveLength(1);
    const meta = JSON.stringify(mine[0]?.metadata);
    expect(meta).not.toContain(String(r.json.token));
    expect(meta).not.toContain(createHash("sha256").update(String(r.json.token)).digest("hex"));
  });

  it("refuses a Redis database, an unknown one and a database that is not ready", async () => {
    const fx = await fixture();
    expect(
      (await call(fx.admin, "POST", `/api/projects/${fx.p.slug}/databases/cache/dumps`)).status,
    ).toBe(400);
    expect(
      (await call(fx.admin, "POST", `/api/projects/${fx.p.slug}/databases/nope/dumps`)).status,
    ).toBe(404);
    await db().update(databases).set({ status: "error" }).where(eq(databases.id, fx.pgId));
    expect((await ask(fx)).status).toBe(409);
    expect(await db().select().from(dbDumps).where(eq(dbDumps.projectId, fx.p.id))).toHaveLength(0);
  });

  it("a second dump for the same database is refused as busy; the next works once the first ends", async () => {
    const fx = await fixture();
    const a = await ask(fx);
    expect(a.status).toBe(202);
    const b = await ask(fx, fx.admin2);
    expect(b.status).toBe(409);
    expect(b.json.error).toBe("busy");
    expect(heldDumpKeyCount()).toBe(1); // the refused one left no key behind
    await db()
      .update(dbDumps)
      .set({ status: "failed", errorCode: "too_large", sealedInput: null })
      .where(eq(dbDumps.id, String(a.json.id)));
    expect((await ask(fx, fx.admin2)).status).toBe(202);
  });

  it("the 6th request in an hour is 429", async () => {
    const fx = await fixture();
    for (let i = 0; i < 5; i++) {
      const r = await ask(fx);
      expect(r.status).toBe(202);
      await db()
        .update(dbDumps)
        .set({ status: "done", sealedInput: null })
        .where(eq(dbDumps.id, String(r.json.id)));
    }
    const sixth = await ask(fx);
    expect(sixth.status).toBe(429);
    expect(Number(sixth.headers.get("retry-after"))).toBeGreaterThan(0);
  });
});

describe("status", () => {
  it("shows the requester's own dump only", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    const own = await call(fx.admin, "GET", `${fx.base}/${id}`);
    expect(own.status).toBe(200);
    expect(own.json).toMatchObject({ id, status: "queued", expiresAt: null, bytes: null });
    expect(JSON.stringify(own.json)).not.toContain(String(r.json.token));
    expect((await call(fx.admin2, "GET", `${fx.base}/${id}`)).status).toBe(404);
    expect((await call(fx.outsider, "GET", `${fx.base}/${id}`)).status).toBe(404);
    // From another project's URL.
    expect(
      (await call(fx.outsider, "GET", `/api/projects/${fx.other.slug}/databases/main/dumps/${id}`))
        .status,
    ).toBe(404);
  });

  it("shows expiry and size when ready, and a fixed code when it failed", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, [new Uint8Array(10), new Uint8Array(5)]);
    const s = await call(fx.admin, "GET", `${fx.base}/${id}`);
    expect(s.json).toMatchObject({ status: "ready", bytes: 15 });
    expect(new Date(String(s.json.expiresAt)).getTime()).toBeGreaterThan(Date.now());
    await db()
      .update(dbDumps)
      .set({ status: "failed", errorCode: "rls_forced" })
      .where(eq(dbDumps.id, id));
    expect((await call(fx.admin, "GET", `${fx.base}/${id}`)).json).toMatchObject({
      status: "failed",
      errorCode: "rls_forced",
    });
    await db().update(dbDumps).set({ errorCode: "weird_new_code" }).where(eq(dbDumps.id, id));
    expect((await call(fx.admin, "GET", `${fx.base}/${id}`)).json.errorCode).toBe("failed");
  });
});

describe("the download", () => {
  it("streams the file once, unsealed, byte for byte, and leaves nothing behind", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    const token = String(r.json.token);
    const { sql, gz, parts } = sampleDump(4);
    await agentMakesDump(id, parts);

    // The stored chunks are ciphertext: the plaintext is nowhere in the table.
    const stored = await db().select().from(dbDumpChunks).where(eq(dbDumpChunks.dumpId, id));
    expect(stored).toHaveLength(parts.length);
    for (const c of stored)
      expect(Buffer.from(c.sealedBody).includes(gz.subarray(100, 140))).toBe(false);

    const res = await call(fx.admin, "GET", fileUrl(fx, id, token));
    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toBe("application/gzip");
    expect(res.headers.get("cache-control")).toBe("no-store");
    expect(res.headers.get("content-length")).toBe(String(gz.length));
    expect(res.headers.get("content-disposition")).toMatch(
      /^attachment; filename="main-\d{8}T\d{6}Z\.sql\.gz"$/,
    );
    expect(Buffer.compare(Buffer.from(res.bytes), gz)).toBe(0);
    expect(gunzipSync(res.bytes).toString()).toBe(sql);

    const row = await rowOf(id);
    expect(row.status).toBe("done");
    expect(row.downloadedAt).not.toBeNull();
    expect(await chunksOf(id)).toBe(0);
    expect(hasDumpKey(id, fx.admin.id)).toBe(false);
    const a = await db().select().from(auditLog).where(eq(auditLog.projectId, fx.p.id));
    const names = a.map((x) => x.action);
    expect(names).toContain("database.dump_requested");
    expect(names).toContain("database.dump_download_started");
    expect(names).toContain("database.dump_downloaded");
    expect(JSON.stringify(a.map((x) => x.metadata))).not.toContain(token);
  });

  it("the link works once: a replay, a second tab and a retry get 410", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(2).parts);
    const url = fileUrl(fx, id, String(r.json.token));
    expect((await call(fx.admin, "GET", url)).status).toBe(200);
    const again = await call(fx.admin, "GET", url);
    expect(again.status).toBe(410);
    expect(again.json).toEqual({ error: "gone" });
  });

  it("two requests at once: exactly one wins", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(3).parts);
    const url = fileUrl(fx, id, String(r.json.token));
    const rs = await Promise.all([call(fx.admin, "GET", url), call(fx.admin, "GET", url)]);
    expect(rs.map((x) => x.status).sort()).toEqual([200, 410]);
  });

  it("a wrong token is 404 and does not spend the link", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(2).parts);
    const wrong = "A".repeat(43);
    for (const t of [wrong, "short", "", `${"A".repeat(42)}!`]) {
      const bad = await call(fx.admin, "GET", fileUrl(fx, id, t));
      expect(bad.status).toBe(404);
      expect(bad.json).toEqual({ error: "not_found" });
    }
    expect((await rowOf(id)).status).toBe("ready");
    expect((await call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)))).status).toBe(200);
  });

  it("a developer is 403 before the token is looked at; another user and another project are 404", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(2).parts);
    const url = fileUrl(fx, id, String(r.json.token));
    expect((await call(fx.dev, "GET", url)).status).toBe(403);
    expect((await call(fx.dev, "GET", fileUrl(fx, id, "A".repeat(43)))).status).toBe(403);
    expect((await call(null, "GET", url)).status).toBe(401);
    // Another admin of the same project, with the right token, still cannot take it.
    expect((await call(fx.admin2, "GET", url)).status).toBe(404);
    expect(
      (
        await call(
          fx.outsider,
          "GET",
          `/api/projects/${fx.other.slug}/databases/main/dumps/${id}/file?t=${r.json.token}`,
        )
      ).status,
    ).toBe(404);
    expect((await rowOf(id)).status).toBe("ready");
    expect(await chunksOf(id)).toBe(2);
  });

  it("an expired dump is 410 (11 minutes old), and its chunks are swept by the agent's SQL", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(2).parts);
    await db()
      .update(dbDumps)
      .set({ expiresAt: new Date(Date.now() - 60_000) })
      .where(eq(dbDumps.id, id));
    const res = await call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)));
    expect(res.status).toBe(410);
    const s = await call(fx.admin, "GET", `${fx.base}/${id}`);
    expect(s.json.status).toBe("expired");
    // The agent's sweeper (db/queries/dumps.sql SweepDbDumpsExpire + SweepDbDumpChunks).
    await db().execute(
      sql`update db_dumps set status='expired' where status in ('ready','downloading') and expires_at < now()`,
    );
    await db().execute(
      sql`delete from db_dump_chunks c using db_dumps d where d.id=c.dump_id and d.status in ('done','failed','expired')`,
    );
    expect(await chunksOf(id)).toBe(0);
  });

  it("after a panel restart the dump cannot be read: it ends as expired and its chunks go", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(2).parts);
    forgetAllDumpKeys(); // what a restart does
    const res = await call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)));
    expect(res.status).toBe(410);
    const row = await rowOf(id);
    expect(row.status).toBe("expired");
    expect(row.errorCode).toBe("panel_restarted");
    expect(await chunksOf(id)).toBe(0);
    // Boot cleanup ends the open ones too.
    const r2 = await ask(fx);
    await agentMakesDump(String(r2.json.id), sampleDump(2).parts);
    forgetAllDumpKeys();
    expect(await expireDumpsAfterRestart()).toBeGreaterThanOrEqual(1);
    expect((await rowOf(String(r2.json.id))).status).toBe("expired");
  });

  it("a key that aged out is the same as a lost one", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(2).parts);
    expireDumpKey(id);
    expect((await call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)))).status).toBe(410);
  });

  it("not ready yet is 409 and spends nothing", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const res = await call(fx.admin, "GET", fileUrl(fx, String(r.json.id), String(r.json.token)));
    expect(res.status).toBe(409);
    expect((await rowOf(String(r.json.id))).status).toBe("queued");
  });

  it("a chunk that does not open ends the download with an error, not a short success", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(3).parts);
    await db()
      .update(dbDumpChunks)
      .set({ sealedBody: Buffer.from("garbage-not-a-sealed-box-at-all-........................") })
      .where(and(eq(dbDumpChunks.dumpId, id), eq(dbDumpChunks.seq, 1)));
    await expect(call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)))).rejects.toThrow();
    const row = await rowOf(id);
    expect(row.status).toBe("failed");
    expect(row.errorCode).toBe("interrupted");
    expect(await chunksOf(id)).toBe(0);
  });

  it("a browser that disconnects midway spends the link and leaves no chunks or key", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await agentMakesDump(id, sampleDump(6).parts);
    const headers = { origin: process.env.BETTER_AUTH_URL ?? "", cookie: fx.admin.cookie };
    const res = await api.request(fileUrl(fx, id, String(r.json.token)), { headers });
    expect(res.status).toBe(200);
    const reader = res.body?.getReader();
    await reader?.read(); // take one chunk
    await reader?.cancel(); // the tab closes
    await vi.waitFor(async () => expect((await rowOf(id)).status).toBe("failed"));
    expect(await chunksOf(id)).toBe(0);
    expect(hasDumpKey(id, fx.admin.id)).toBe(false);
    expect((await call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)))).status).toBe(410);
  });

  it("a slow reader holds the panel to a few chunks, not the whole file", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    const chunk = new Uint8Array(1 << 20);
    crypto.getRandomValues(chunk.subarray(0, 65536));
    const parts = Array.from({ length: 12 }, () => chunk);
    await agentMakesDump(id, parts);
    const headers = { origin: process.env.BETTER_AUTH_URL ?? "", cookie: fx.admin.cookie };
    const res = await api.request(fileUrl(fx, id, String(r.json.token)), { headers });
    const reader = res.body?.getReader();
    await reader?.read();
    await new Promise((r) => setTimeout(r, 400)); // the reader stalls
    // Backpressure: the panel has not run ahead and emptied the table.
    const left = await chunksOf(id);
    expect(left).toBeGreaterThanOrEqual(parts.length - 4);
    await reader?.cancel();
  });
});

describe("memory", () => {
  it("a 250 MiB dump streams with the panel's memory growing by under 100 MiB", async () => {
    const fx = await fixture();
    const r = await ask(fx);
    const id = String(r.json.id);
    await sodium.ready;
    // One sealed 1 MiB chunk stored 250 times: valid for every seq, and no test-side copies.
    const plain = new Uint8Array(1 << 20);
    crypto.getRandomValues(plain.subarray(0, 65536));
    const [d] = await db().select().from(dbDumps).where(eq(dbDumps.id, id));
    const input = JSON.parse(
      sodium.to_string(
        sodium.crypto_box_seal_open(
          d?.sealedInput ?? new Uint8Array(),
          kp.publicKey,
          kp.privateKey,
        ),
      ),
    ) as { result_key: string };
    const pub = sodium.from_base64(input.result_key, sodium.base64_variants.ORIGINAL);
    const sealedBody = Buffer.from(sodium.crypto_box_seal(plain, pub));
    const N = 250;
    for (let i = 0; i < N; i += 50) {
      await db()
        .insert(dbDumpChunks)
        .values(
          Array.from({ length: Math.min(50, N - i) }, (_, k) => ({
            dumpId: id,
            seq: i + k,
            sealedBody,
          })),
        );
    }
    await db()
      .update(dbDumps)
      .set({
        status: "ready",
        sealedInput: null,
        chunkCount: N,
        bytes: N * plain.length,
        expiresAt: new Date(Date.now() + 600_000),
      })
      .where(eq(dbDumps.id, id));
    globalThis.gc?.();
    const start = process.memoryUsage().rss;
    let peak = start;
    const headers = { origin: process.env.BETTER_AUTH_URL ?? "", cookie: fx.admin.cookie };
    const res = await api.request(fileUrl(fx, id, String(r.json.token)), { headers });
    const reader = res.body?.getReader();
    let got = 0;
    while (reader) {
      const { done, value } = await reader.read();
      if (done) break;
      got += value.length;
      if (got % (16 << 20) === 0) peak = Math.max(peak, process.memoryUsage().rss);
    }
    expect(got).toBe(N * plain.length);
    expect(peak - start).toBeLessThan(100 << 20);
    expect((await rowOf(id)).status).toBe("done");
  }, 120_000);
});

describe("the no-leak rules", () => {
  it("a download writes no token or content to the console", async () => {
    const fx = await fixture();
    const logs: string[] = [];
    for (const m of ["log", "error", "warn", "info"] as const) {
      vi.spyOn(console, m).mockImplementation((...a: unknown[]) => void logs.push(a.join(" ")));
    }
    const r = await ask(fx);
    const id = String(r.json.id);
    const { parts } = sampleDump(2);
    await agentMakesDump(id, parts);
    await call(fx.admin, "GET", fileUrl(fx, id, String(r.json.token)));
    await call(fx.admin, "GET", fileUrl(fx, id, "B".repeat(43)));
    const out = logs.join("\n");
    expect(out).not.toContain(String(r.json.token));
    expect(out).not.toContain("B".repeat(43));
    expect(out).toContain("GET /api/projects"); // the request log ran, without the query
    expect(out).not.toContain("?t=");
  });
});
