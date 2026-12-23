import { type ServerType, serve } from "@hono/node-server";
import { api } from "@server/app";
import { auditLog, databases, db, dbRequests, dbResults, jobs } from "@server/db";
import { browserTuning } from "@server/routes/db-browser";
import { forgetAllResultKeys, heldKeyCount } from "@server/routes/dbresult";
import { and, eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import type { DbRequestInput, DbResultBody } from "../../src/shared/contracts";
import { makeProject, makeUser, type TestUser, tag } from "./helpers";

// A stand-in for the agent: same contracts, same sealing. It opens the sealed
// input with the agent key, and seals an answer to the request's own result key.

// The panel's seal() reads the agent key from the shared platform_keys row, which
// other test files rewrite in parallel. So this file swaps seal() for the same
// crypto_box_seal against its own key pair.
const h = vi.hoisted(() => ({
  pub: null as Uint8Array | null,
  missing: false,
  holdFails: false,
}));
// The result key can fail to be held (a full table, a race). The request must then
// be refused before any job exists.
vi.mock("@server/routes/dbresult", async (orig) => {
  const real = await orig<typeof import("@server/routes/dbresult")>();
  return {
    ...real,
    newResultKey: async () => {
      const k = await real.newResultKey();
      return { ...k, hold: (id: string, u: string) => (h.holdFails ? false : k.hold(id, u)) };
    },
  };
});
vi.mock("@server/seal", async () => {
  const { default: sodium } = await import("libsodium-wrappers");
  const { ApiError } = await import("@server/rules");
  return {
    AGENT_KEY_NAME: "agent-secrets",
    resetKeyCache: () => {},
    seal: async (plain: string) => {
      await sodium.ready;
      if (h.missing || !h.pub) throw new ApiError(503, "agent_key_missing");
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
  h.missing = false;
  h.holdFails = false;
  forgetAllResultKeys();
  browserTuning.waitMs = 20_000;
});
// Databases are counted platform-wide (12) and by disk budget, so each test clears its own.
const made: string[] = [];
afterEach(async () => {
  if (made.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, made.splice(0)));
  vi.restoreAllMocks();
  browserTuning.waitMs = 20_000;
});

const SECRET = `s3cret-${tag()}-value`; // appears in SQL, filters, keys and rows below

async function raw(
  user: Pick<TestUser, "cookie"> | null,
  method: string,
  path: string,
  body?: unknown,
  rawBody?: string,
) {
  const headers: Record<string, string> = { origin: process.env.BETTER_AUTH_URL ?? "" };
  if (user?.cookie) headers.cookie = user.cookie;
  const hasBody = body !== undefined || rawBody !== undefined;
  if (hasBody) headers["content-type"] = "application/json";
  const res = await api.request(path, {
    method,
    headers,
    body: !hasBody ? undefined : (rawBody ?? JSON.stringify(body)),
  });
  const text = await res.text();
  let json: Record<string, unknown> = {};
  try {
    json = text ? JSON.parse(text) : {};
  } catch {
    // not JSON
  }
  return { status: res.status, json, text, headers: res.headers };
}

async function addDb(
  projectId: string,
  slug: string,
  kind: "postgres" | "redis" = "postgres",
  status = "ready",
) {
  const [row] = await db()
    .insert(databases)
    .values({
      projectId,
      slug,
      kind,
      version: kind === "postgres" ? "18" : "7",
      status,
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

type Fixture = Awaited<ReturnType<typeof fixture>>;
async function fixture() {
  const owner = await makeUser();
  const admin = await makeUser();
  const dev = await makeUser();
  const dev2 = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const platform = await makeUser({ admin: true });
  const p = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [dev, "developer"],
    [dev2, "developer"],
    [viewer, "viewer"],
  ]);
  const other = await makeProject([[outsider, "owner"]]);
  const pgId = await addDb(p.id, "main");
  await addDb(p.id, "cache", "redis");
  const otherDbId = await addDb(other.id, "main");
  await addDb(other.id, "theirs");
  const base = `/api/projects/${p.slug}/databases/main/browse`;
  return { owner, admin, dev, dev2, viewer, outsider, platform, p, other, pgId, otherDbId, base };
}

const READ_SQL = `select * from users where name = '${SECRET}'`;
const readBody = { op: "pg.query", sql: READ_SQL, params: [SECRET], maxRows: 100 };

// What the fake agent saw and what it answers with.
async function agentAnswers(
  requestId: string,
  answer: DbResultBody | { fail: string },
  opts: { notify?: boolean } = {},
): Promise<DbRequestInput> {
  const [r] = await db().select().from(dbRequests).where(eq(dbRequests.id, requestId));
  if (!r?.sealedInput) throw new Error("no sealed input");
  const input = JSON.parse(
    sodium.to_string(sodium.crypto_box_seal_open(r.sealedInput, kp.publicKey, kp.privateKey)),
  ) as DbRequestInput;
  if ("fail" in answer) {
    await db()
      .update(dbRequests)
      .set({ status: "failed", errorCode: answer.fail, sealedInput: null, finishedAt: new Date() })
      .where(eq(dbRequests.id, requestId));
  } else {
    const sealed = sodium.crypto_box_seal(
      JSON.stringify(answer),
      sodium.from_base64(input.result_key, sodium.base64_variants.ORIGINAL),
    );
    await db()
      .insert(dbResults)
      .values({
        requestId,
        sealedBody: Buffer.from(sealed),
        expiresAt: new Date(Date.now() + 120_000),
      });
    await db()
      .update(dbRequests)
      .set({ status: "done", sealedInput: null, finishedAt: new Date() })
      .where(eq(dbRequests.id, requestId));
  }
  if (opts.notify ?? true) await db().execute(sql`select pg_notify('db_results', ${requestId})`);
  return input;
}

async function latestRequest(userId: string) {
  for (let i = 0; i < 100; i++) {
    const [r] = await db()
      .select()
      .from(dbRequests)
      .where(eq(dbRequests.userId, userId))
      .orderBy(sql`${dbRequests.id} desc`)
      .limit(1);
    if (r) return r;
    await new Promise((res) => setTimeout(res, 20));
  }
  throw new Error("no request appeared");
}

// Submit with a short wait: the POST answers 202 and gives the id.
async function submitPending(user: TestUser, f: Fixture, body: unknown = readBody) {
  browserTuning.waitMs = 0;
  const res = await raw(user, "POST", `${f.base}/read`, body);
  browserTuning.waitMs = 20_000;
  expect(res.status).toBe(202);
  return res.json.id as string;
}

const ROWS: DbResultBody = {
  ms: 3,
  columns: [{ Name: "name", Type: "text" } as never],
  rows: [[{ v: SECRET }]],
  row_count: 1,
};

describe("every role", () => {
  it("lets developer, admin, owner and a platform admin read; the viewer and outsiders cannot", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    for (const u of [f.dev, f.admin, f.owner, f.platform]) {
      const res = await raw(u, "POST", `${f.base}/read`, { op: "pg.schema" });
      expect(res.status).toBe(202);
    }
    // the cap is 3 open per user, each user here has one
    const viewer = await raw(f.viewer, "POST", `${f.base}/read`, { op: "pg.schema" });
    expect(viewer.status).toBe(403);
    expect(viewer.json.needs).toBe("developer");
    const out = await raw(f.outsider, "POST", `${f.base}/read`, { op: "pg.schema" });
    expect(out.status).toBe(404);
    const anon = await raw(null, "POST", `${f.base}/read`, { op: "pg.schema" });
    expect(anon.status).toBe(401);
  });

  it("allows writes only for admin, owner and platform admin", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const w = { op: "pg.exec", sql: "delete from t", confirm: "simple" };
    expect((await raw(f.dev, "POST", `${f.base}/write`, w)).status).toBe(403);
    expect((await raw(f.viewer, "POST", `${f.base}/write`, w)).status).toBe(403);
    expect((await raw(f.outsider, "POST", `${f.base}/write`, w)).status).toBe(404);
    for (const u of [f.admin, f.owner, f.platform]) {
      expect((await raw(u, "POST", `${f.base}/write`, w)).status).toBe(202);
    }
    const [j] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.admin.id));
    expect(j?.type).toBe("db_write");
    const [r] = await db().select().from(dbRequests).where(eq(dbRequests.userId, f.admin.id));
    expect(r?.mode).toBe("write");
  });

  it("checks can() before validating: an outsider or viewer with a junk body gets 404 or 403, not 400", async () => {
    const f = await fixture();
    const junk = { op: "nope", sql: SECRET };
    expect((await raw(f.outsider, "POST", `${f.base}/read`, junk)).status).toBe(404);
    expect((await raw(f.viewer, "POST", `${f.base}/read`, junk)).status).toBe(403);
    expect((await raw(f.dev, "POST", `${f.base}/write`, junk)).status).toBe(403);
    expect((await raw(f.viewer, "POST", `${f.base}/read`, undefined, "{not json")).status).toBe(
      403,
    );
  });
});

describe("the flow", () => {
  it("answers the POST in one go when the agent is quick, once, to the requester only", async () => {
    const f = await fixture();
    const post = raw(f.dev, "POST", `${f.base}/read`, readBody);
    const r = await latestRequest(f.dev.id);
    expect(r.status).toBe("queued");
    expect(r.op).toBe("pg.query");
    expect(r.mode).toBe("read");
    // Nothing the user typed is stored in the clear.
    expect(Buffer.from(r.sealedInput ?? []).includes(Buffer.from(SECRET))).toBe(false);
    const [job] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(job?.type).toBe("db_read");
    expect(job?.payload).toEqual({ request_id: r.id });
    expect(job?.projectId).toBe(f.p.id);

    const seen = await agentAnswers(r.id, ROWS);
    expect(seen.sql).toBe(READ_SQL);
    expect(seen.params).toEqual([SECRET]);
    expect(seen.max_rows).toBe(100);
    expect(seen.result_key.length).toBeGreaterThan(40);

    const res = await post;
    expect(res.status).toBe(200);
    expect((res.json as unknown as DbResultBody).rows?.[0]?.[0]?.v).toBe(SECRET);
    expect(res.headers.get("cache-control")).toBe("no-store");

    // Delivered once: the row is gone and so is the key.
    expect(await db().select().from(dbResults).where(eq(dbResults.requestId, r.id))).toHaveLength(
      0,
    );
    expect(heldKeyCount()).toBe(0);
    const again = await raw(f.dev, "GET", `${f.base}/requests/${r.id}`);
    expect(again.status).toBe(404);
  });

  it("answers 202 first, then the GET delivers the result once", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    const wait = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(wait.status).toBe(202);
    expect(wait.json.status).toBe("queued");
    await agentAnswers(id, ROWS);
    const got = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(got.status).toBe(200);
    expect((got.json as unknown as DbResultBody).row_count).toBe(1);
    expect((await raw(f.dev, "GET", `${f.base}/requests/${id}`)).status).toBe(404);
  });

  it("wakes a waiting POST from the agent's notification without polling", async () => {
    const f = await fixture();
    const t0 = Date.now();
    const post = raw(f.dev, "POST", `${f.base}/read`, { op: "pg.schema" });
    const r = await latestRequest(f.dev.id);
    await new Promise((res) => setTimeout(res, 150));
    await agentAnswers(r.id, { ms: 1, schema: [] });
    const res = await post;
    expect(res.status).toBe(200);
    expect(Date.now() - t0).toBeLessThan(2500);
  });

  it("reports a failed request as a fixed code and clears the key", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, { fail: "busy" });
    const res = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(res.status).toBe(422);
    expect(res.json).toEqual({ error: "busy" });
    expect(heldKeyCount()).toBe(0);
  });

  it("passes the redis ops through and clears the expire seconds when null", async () => {
    const f = await fixture();
    const base = `/api/projects/${f.p.slug}/databases/cache/browse`;
    browserTuning.waitMs = 0;
    const del = await raw(f.admin, "POST", `${base}/write`, {
      op: "redis.del",
      keys: [SECRET],
      confirm: "simple",
    });
    expect(del.status).toBe(202);
    const exp = await raw(f.admin, "POST", `${base}/write`, {
      op: "redis.expire",
      key: SECRET,
      seconds: null,
    });
    expect(exp.status).toBe(202);
    const input = await agentAnswers(exp.json.id as string, { ms: 1 });
    expect(input.seconds).toBeUndefined();
    expect(input.key).toBe(SECRET);
    // a postgres op against a redis database is refused
    const wrong = await raw(f.dev, "POST", `${base}/read`, { op: "pg.schema" });
    expect(wrong.status).toBe(400);
    expect(wrong.json.error).toBe("bad_request");
    const audits = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, f.p.id), eq(auditLog.actorId, f.admin.id)));
    expect(audits.map((a) => a.action).sort()).toEqual(["database.redis.delete", "database.write"]);
  });
});

describe("a result key that cannot be held", () => {
  it("refuses the request before any request row or job exists", async () => {
    const f = await fixture();
    h.holdFails = true;
    const res = await raw(f.dev, "POST", `${f.base}/read`, readBody);
    expect(res.status).toBe(503);
    expect(res.json.error).toBe("busy");
    expect(
      await db().select().from(dbRequests).where(eq(dbRequests.userId, f.dev.id)),
    ).toHaveLength(0);
    expect(await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id))).toHaveLength(0);
  });
});

describe("whose request and which database", () => {
  it("gives another user (even an owner or platform admin) 404, and leaves the result for the requester", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, ROWS);
    for (const u of [f.dev2, f.admin, f.owner, f.platform, f.outsider]) {
      const res = await raw(u, "GET", `${f.base}/requests/${id}`);
      expect(res.status).toBe(404);
      expect(res.text).not.toContain(SECRET);
    }
    // not consumed by the attempts above
    expect(await db().select().from(dbResults).where(eq(dbResults.requestId, id))).toHaveLength(1);
    const mine = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(mine.status).toBe(200);
  });

  it("gives another user 404 on cancel and does not cancel", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    const res = await raw(f.admin, "POST", `${f.base}/requests/${id}/cancel`);
    expect(res.status).toBe(404);
    const [r] = await db().select().from(dbRequests).where(eq(dbRequests.id, id));
    expect(r?.status).toBe("queued");
    expect(r?.cancelRequested).toBe(false);
  });

  it("treats a database of another project as 404, by slug and by request id", async () => {
    const f = await fixture();
    // "theirs" exists only in the other project
    const miss = await raw(
      f.dev,
      "POST",
      `/api/projects/${f.p.slug}/databases/theirs/browse/read`,
      {
        op: "pg.schema",
      },
    );
    expect(miss.status).toBe(404);
    expect(miss.json.error).toBe("not_found");
    // the other project's route, as a member of this one
    const foreign = await raw(
      f.dev,
      "POST",
      `/api/projects/${f.other.slug}/databases/main/browse/read`,
      {
        op: "pg.schema",
      },
    );
    expect(foreign.status).toBe(404);
    // my request id, asked through the other project's database
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, ROWS);
    const viaSibling = await raw(
      f.dev,
      "GET",
      `/api/projects/${f.p.slug}/databases/cache/browse/requests/${id}`,
    );
    expect(viaSibling.status).toBe(404);
    const viaOther = await raw(
      f.outsider,
      "GET",
      `/api/projects/${f.other.slug}/databases/main/browse/requests/${id}`,
    );
    expect(viaOther.status).toBe(404);
    expect(await db().select().from(dbResults).where(eq(dbResults.requestId, id))).toHaveLength(1);
    expect(f.otherDbId).not.toBe(f.pgId);
  });

  it("refuses a database that is not ready and an unknown one", async () => {
    const f = await fixture();
    await addDb(f.p.id, "booting", "postgres", "creating");
    const b = `/api/projects/${f.p.slug}/databases`;
    expect(
      (await raw(f.dev, "POST", `${b}/booting/browse/read`, { op: "pg.schema" })).json.error,
    ).toBe("db_unreachable");
    expect((await raw(f.dev, "POST", `${b}/nope/browse/read`, { op: "pg.schema" })).status).toBe(
      404,
    );
    expect(
      (await raw(f.dev, "GET", `${b}/nope/browse/requests/${crypto.randomUUID()}`)).status,
    ).toBe(404);
  });
});

describe("expiry and restarts", () => {
  it("does not deliver an expired result and clears it", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, ROWS);
    await db()
      .update(dbResults)
      .set({ expiresAt: new Date(Date.now() - 1000) })
      .where(eq(dbResults.requestId, id));
    const res = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(res.status).toBe(404);
    expect(res.text).not.toContain(SECRET);
    expect(await db().select().from(dbResults).where(eq(dbResults.requestId, id))).toHaveLength(0);
    expect(heldKeyCount()).toBe(0);
  });

  it("cannot read a result after the panel restarts (the key is gone), and the row is still cleared", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, ROWS);
    forgetAllResultKeys(); // what a restart does
    const res = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(res.status).toBe(404);
    expect(res.text).not.toContain(SECRET);
    expect(await db().select().from(dbResults).where(eq(dbResults.requestId, id))).toHaveLength(0);
    // the sealed body was never readable with the agent's own key either
  });

  it("cannot open the stored body with the agent's key", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, ROWS);
    const [row] = await db().select().from(dbResults).where(eq(dbResults.requestId, id));
    expect(() =>
      sodium.crypto_box_seal_open(row?.sealedBody ?? new Uint8Array(), kp.publicKey, kp.privateKey),
    ).toThrow();
  });

  it("refuses a result over 3 MiB", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    const big = { ms: 1, value: { v: "x".repeat(3 * 1024 * 1024 + 10) } };
    await agentAnswers(id, big);
    const res = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(res.json).toEqual({ error: "too_large" });
  });

  it("cancels a queued request, its job and any result", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    const res = await raw(f.dev, "POST", `${f.base}/requests/${id}/cancel`);
    expect(res.status).toBe(200);
    expect(res.json).toEqual({ id, status: "cancelled" });
    const [r] = await db().select().from(dbRequests).where(eq(dbRequests.id, id));
    expect(r?.status).toBe("cancelled");
    expect(r?.sealedInput).toBeNull();
    const [j] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(j?.status).toBe("cancelled");
    expect(heldKeyCount()).toBe(0);
    const get = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(get.json).toEqual({ error: "cancelled" });
  });

  it("asks the agent to stop a running request", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f);
    await db().update(dbRequests).set({ status: "running" }).where(eq(dbRequests.id, id));
    const res = await raw(f.dev, "POST", `${f.base}/requests/${id}/cancel`);
    expect(res.status).toBe(202);
    expect(res.json.status).toBe("cancelling");
    const [r] = await db().select().from(dbRequests).where(eq(dbRequests.id, id));
    expect(r?.cancelRequested).toBe(true);
  });
});

// Aborts behave differently through a real socket than through api.request, so
// these use a real server on a loopback port.
describe("client abort while the POST waits", () => {
  let server: ServerType;
  let origin = "";
  beforeAll(async () => {
    await new Promise<void>((resolve) => {
      server = serve({ fetch: api.fetch, port: 0, hostname: "127.0.0.1" }, (info) => {
        origin = `http://127.0.0.1:${info.port}`;
        resolve();
      });
    });
  });
  afterAll(() => {
    server.close();
  });

  const post = (u: TestUser, f: Fixture, ctl: AbortController) =>
    fetch(`${origin}${f.base}/read`, {
      method: "POST",
      headers: {
        cookie: u.cookie,
        "content-type": "application/json",
        origin: process.env.BETTER_AUTH_URL ?? "",
      },
      body: JSON.stringify(readBody),
      signal: ctl.signal,
    }).catch(() => null);

  async function until<T>(fn: () => Promise<T | undefined | false>): Promise<T> {
    for (let i = 0; i < 100; i++) {
      const v = await fn();
      if (v) return v;
      await new Promise((r) => setTimeout(r, 50));
    }
    throw new Error("timed out");
  }

  it("cancels a queued request, its job and its key, and frees the slot", async () => {
    const f = await fixture();
    const ctl = new AbortController();
    const pending = post(f.dev, f, ctl);
    const r = await latestRequest(f.dev.id);
    await until(async () => heldKeyCount() === 1);
    ctl.abort();
    await pending;
    const done = await until(async () => {
      const [x] = await db().select().from(dbRequests).where(eq(dbRequests.id, r.id));
      return x?.status === "cancelled" ? x : undefined;
    });
    expect(done.cancelRequested).toBe(true);
    expect(done.sealedInput).toBeNull();
    const [j] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(j?.status).toBe("cancelled");
    expect(heldKeyCount()).toBe(0);
    // slot freed: three more are accepted
    browserTuning.waitMs = 0;
    for (let i = 0; i < 3; i++) {
      expect((await raw(f.dev, "POST", `${f.base}/read`, { op: "pg.schema" })).status).toBe(202);
    }
  });

  it("asks the agent to stop a request that is already running", async () => {
    const f = await fixture();
    const ctl = new AbortController();
    const pending = post(f.dev, f, ctl);
    const r = await latestRequest(f.dev.id);
    await db().update(dbRequests).set({ status: "running" }).where(eq(dbRequests.id, r.id));
    ctl.abort();
    await pending;
    const x = await until(async () => {
      const [row] = await db().select().from(dbRequests).where(eq(dbRequests.id, r.id));
      return row?.cancelRequested ? row : undefined;
    });
    expect(x.status).toBe("running");
    expect(heldKeyCount()).toBe(0);
  });

  it("does not cancel after a 202 was sent", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const ctl = new AbortController();
    const res = await fetch(`${origin}${f.base}/read`, {
      method: "POST",
      headers: {
        cookie: f.dev.cookie,
        "content-type": "application/json",
        origin: process.env.BETTER_AUTH_URL ?? "",
      },
      body: JSON.stringify(readBody),
      signal: ctl.signal,
    });
    expect(res.status).toBe(202);
    const { id } = (await res.json()) as { id: string };
    ctl.abort();
    await new Promise((r) => setTimeout(r, 300));
    const [x] = await db().select().from(dbRequests).where(eq(dbRequests.id, id));
    expect(x?.status).toBe("queued");
    expect(x?.cancelRequested).toBe(false);
    expect(heldKeyCount()).toBe(1);
  });
});

describe("limits", () => {
  it("allows 3 open requests per user and answers the 4th with 429 too_many", async () => {
    const f = await fixture();
    await submitPending(f.dev, f);
    await submitPending(f.dev, f);
    await submitPending(f.dev, f);
    browserTuning.waitMs = 0;
    const fourth = await raw(f.dev, "POST", `${f.base}/read`, { op: "pg.schema" });
    expect(fourth.status).toBe(429);
    expect(fourth.json).toEqual({ error: "too_many" });
    // another user is not affected
    expect((await raw(f.dev2, "POST", `${f.base}/read`, { op: "pg.schema" })).status).toBe(202);
    // and nothing was stored for the refused one
    const open = await db().select().from(dbRequests).where(eq(dbRequests.userId, f.dev.id));
    expect(open).toHaveLength(3);
  });

  it("holds the cap under a burst of parallel requests", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const all = await Promise.all(
      Array.from({ length: 8 }, () => raw(f.dev, "POST", `${f.base}/read`, { op: "pg.schema" })),
    );
    expect(all.filter((r) => r.status === 202)).toHaveLength(3);
    expect(all.filter((r) => r.status === 429)).toHaveLength(5);
  });

  it("frees a slot when a request finishes or is cancelled", async () => {
    const f = await fixture();
    const a = await submitPending(f.dev, f);
    await submitPending(f.dev, f);
    await submitPending(f.dev, f);
    await raw(f.dev, "POST", `${f.base}/requests/${a}/cancel`);
    browserTuning.waitMs = 0;
    expect((await raw(f.dev, "POST", `${f.base}/read`, { op: "pg.schema" })).status).toBe(202);
  });

  it("rejects a body over 128 KiB with 413 and fixed text", async () => {
    const f = await fixture();
    const res = await raw(f.dev, "POST", `${f.base}/read`, {
      op: "pg.query",
      sql: `select '${SECRET}${"x".repeat(130 * 1024)}'`,
      maxRows: 10,
    });
    expect(res.status).toBe(413);
    expect(res.json).toEqual({ error: "too_large" });
    expect(res.text).not.toContain(SECRET);
  });

  it("rejects SQL over 64 KiB, bad pages and ops, and junk JSON, saying only which field", async () => {
    const f = await fixture();
    const cases: unknown[] = [
      { op: "pg.query", sql: `${SECRET} ${"é".repeat(40_000)}`, maxRows: 10 }, // 80 KB in bytes
      { op: "pg.query", sql: SECRET, maxRows: 5000 },
      {
        op: "pg.rows",
        schema: "public",
        table: SECRET,
        filters: [],
        sort: [],
        page: -1,
        pageSize: 25,
      },
      {
        op: "pg.rows",
        schema: "public",
        table: SECRET,
        filters: [],
        sort: [],
        page: 0,
        pageSize: 7,
      },
      { op: `${SECRET}.nope` },
      { op: "pg.query", sql: SECRET, params: Array(51).fill(SECRET), maxRows: 1 },
      { op: "redis.scan", pattern: SECRET, cursor: "0", count: 5 },
    ];
    for (const body of cases) {
      const res = await raw(f.dev, "POST", `${f.base}/read`, body);
      expect(res.status).toBe(400);
      expect(res.json.error).toBe("bad_request");
      expect(res.text).not.toContain(SECRET);
    }
    const junk = await raw(f.dev, "POST", `${f.base}/read`, undefined, `{"sql":"${SECRET}`);
    expect(junk.status).toBe(400);
    expect(junk.text).not.toContain(SECRET);
    expect(
      await db().select().from(dbRequests).where(eq(dbRequests.userId, f.dev.id)),
    ).toHaveLength(0);
  });

  it("makes a typed write carry the database name", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const bad = await raw(f.admin, "POST", `${f.base}/write`, {
      op: "pg.exec",
      sql: "drop table t",
      confirm: "typed",
      typedName: "wrong",
    });
    expect(bad.status).toBe(400);
    expect(bad.json.error).toBe("needs_confirm");
    const ok = await raw(f.admin, "POST", `${f.base}/write`, {
      op: "pg.exec",
      sql: "drop table t",
      confirm: "typed",
      typedName: "main",
    });
    expect(ok.status).toBe(202);
    const [a] = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, f.admin.id), eq(auditLog.action, "database.write")));
    expect(a?.metadata).toMatchObject({ destructive: true, stmtKind: "drop", statements: 1 });
    expect(JSON.stringify(a?.metadata)).not.toContain("drop table");
  });

  it("answers 503 not_configured when the agent has not published a key", async () => {
    const f = await fixture();
    h.missing = true;
    const res = await raw(f.dev, "POST", `${f.base}/read`, { op: "pg.schema" });
    expect(res.status).toBe(503);
    expect(res.json.error).toBe("not_configured");
    expect(
      await db().select().from(dbRequests).where(eq(dbRequests.userId, f.dev.id)),
    ).toHaveLength(0);
  });
});

describe("nothing sensitive in logs, audit rows, jobs or error bodies", () => {
  it("keeps SQL, values, keys and rows out of everything but the sealed bodies", async () => {
    const logs: string[] = [];
    for (const m of ["log", "error", "warn", "info", "debug"] as const) {
      vi.spyOn(console, m).mockImplementation((...a: unknown[]) => {
        logs.push(
          a.map((x) => (x instanceof Error ? `${x.message}\n${x.stack}` : String(x))).join(" "),
        );
      });
    }
    const f = await fixture();
    const q = `?filter=${SECRET}`; // a query string must never be logged either

    // reads of every shape
    const id = await submitPending(f.dev, f);
    await agentAnswers(id, ROWS);
    expect((await raw(f.dev, "GET", `${f.base}/requests/${id}${q}`)).status).toBe(200);
    browserTuning.waitMs = 0;
    const rows = await raw(f.dev, "POST", `${f.base}/read${q}`, {
      op: "pg.rows",
      schema: "public",
      table: "accounts",
      filters: [{ column: "email", op: "eq", value: SECRET }],
      sort: [{ column: "email", dir: "asc" }],
      page: 0,
      pageSize: 25,
    });
    expect(rows.status).toBe(202);
    await raw(f.admin, "POST", `${f.base}/write`, {
      op: "pg.exec",
      sql: `update t set a='${SECRET}'`,
      params: [SECRET],
      confirm: "simple",
    });
    const rb = `/api/projects/${f.p.slug}/databases/cache/browse`;
    await raw(f.admin, "POST", `${rb}/read`, { op: "redis.key", key: SECRET });
    await raw(f.admin, "POST", `${rb}/write`, {
      op: "redis.del",
      keys: [SECRET],
      confirm: "simple",
    });

    // error bodies
    const errs = [
      await raw(f.dev, "POST", `${f.base}/read`, { op: "pg.query", sql: SECRET, maxRows: 0 }),
      await raw(f.dev, "POST", `${f.base}/read`, undefined, `{"op":"${SECRET}`),
      await raw(f.dev, "POST", `${f.base}/write`, { sql: SECRET }),
      await raw(f.dev, "POST", `${f.base}/read`, {
        op: "pg.query",
        sql: `${SECRET}${"x".repeat(200_000)}`,
        maxRows: 1,
      }),
      await raw(f.outsider, "POST", `${f.base}/read`, readBody),
    ];
    for (const e of errs) expect(e.text).not.toContain(SECRET);

    // a driver failure whose message carries the query and its parameters, as drizzle's do
    const boom = vi
      .spyOn(db(), "transaction")
      .mockRejectedValue(new Error(`Failed query: insert into db_requests ... params: ${SECRET}`));
    const f2 = await fixture();
    const fail = await raw(f2.dev, "POST", `${f2.base}/read`, readBody);
    boom.mockRestore();
    expect(fail.status).toBe(500);
    expect(fail.json).toEqual({ error: "internal" });
    expect(fail.text).not.toContain(SECRET);
    expect(fail.headers.get("cache-control")).toBe("no-store");

    // Cache-Control on every kind of answer
    for (const r of [rows, ...errs]) expect(r.headers.get("cache-control")).toBe("no-store");

    // logs: the request log and the error handler
    expect(logs.length).toBeGreaterThan(5);
    expect(logs.join("\n")).not.toContain(SECRET);
    expect(logs.join("\n")).not.toContain("Failed query");
    expect(logs.some((l) => l.includes("/browse/read"))).toBe(true); // it did log paths

    // audit rows (all of them, every project)
    const audits = await db().select().from(auditLog);
    const mine = audits.filter((a) => a.action.startsWith("database."));
    expect(mine.length).toBeGreaterThanOrEqual(5);
    expect(JSON.stringify(mine)).not.toContain(SECRET);
    const rowsAudit = mine.find((a) => a.action === "database.rows");
    expect(rowsAudit?.metadata).toMatchObject({
      op: "pg.rows",
      mode: "read",
      engine: "postgres",
      table: "public.accounts",
      filters: [{ column: "email", op: "eq" }],
    });
    expect(JSON.stringify(rowsAudit?.metadata)).not.toContain('"value"');

    // job payloads and request rows (the sealed bytes are opaque)
    const js = await db().select().from(jobs).where(sql`${jobs.type} in ('db_read','db_write')`);
    expect(JSON.stringify(js)).not.toContain(SECRET);
    const rs = await db().select().from(dbRequests);
    for (const r of rs) {
      expect(Buffer.from(r.sealedInput ?? []).includes(Buffer.from(SECRET))).toBe(false);
      expect(JSON.stringify({ ...r, sealedInput: null })).not.toContain(SECRET);
    }
  });
});

// ---- the grid's Apply: structured edits, built into statements on the server ------------------

describe("pg.batch (the Tables grid's Apply)", () => {
  const upd = (id: number, name: string) => ({
    kind: "update",
    key: { id: String(id) },
    changes: [{ column: "name", old: `old-${id}`, value: name }],
  });
  const body = (edits: unknown[], extra: Record<string, unknown> = {}) => ({
    op: "pg.batch",
    schema: "public",
    table: "users",
    primaryKey: ["id"],
    edits,
    confirm: "simple",
    ...extra,
  });

  it("checks can() first: a developer or viewer is refused, an outsider gets 404, even with a junk body", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const ok = body([upd(1, "x")]);
    expect((await raw(f.dev, "POST", `${f.base}/write`, ok)).status).toBe(403);
    expect((await raw(f.viewer, "POST", `${f.base}/write`, ok)).status).toBe(403);
    expect((await raw(f.dev, "POST", `${f.base}/write`, body([]))).status).toBe(403);
    expect((await raw(f.outsider, "POST", `${f.base}/write`, ok)).status).toBe(404);
    expect((await raw(null, "POST", `${f.base}/write`, ok)).status).toBe(401);
    expect(await db().select().from(dbRequests).where(eq(dbRequests.databaseId, f.pgId))).toEqual(
      [],
    );
  });

  it("lets an admin queue it: the agent receives parameterised statements and the check, the audit row holds no values", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const edits = [
      upd(1, SECRET),
      { kind: "insert", values: [{ column: "name", value: null }] },
      { kind: "delete", key: { id: "7" } },
    ];
    const res = await raw(f.admin, "POST", `${f.base}/write`, body(edits));
    expect(res.status).toBe(202);
    const [job] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.admin.id));
    expect(job?.type).toBe("db_write");
    const r = await latestRequest(f.admin.id);
    expect(r.op).toBe("pg.exec");
    expect(r.mode).toBe("write");
    const seen = await agentAnswers(r.id, { ms: 1, row_count: 0 });
    expect(seen.op).toBe("pg.exec");
    expect(seen.sql).toBeUndefined();
    expect(seen.batch).toHaveLength(3);
    expect(seen.batch?.[0]).toEqual({
      sql: `UPDATE "public"."users" SET "name" = $1 WHERE "id" = $2 AND "name"::text IS NOT DISTINCT FROM $3::text`,
      params: [SECRET, "1", "old-1"],
      expected_rows: 1,
    });
    expect(seen.batch?.[1]).toEqual({
      sql: `INSERT INTO "public"."users" ("name") VALUES ($1)`,
      params: [null],
      expected_rows: 1,
    });
    expect(seen.batch?.[2]?.sql).toBe(`DELETE FROM "public"."users" WHERE "id" = $1`);
    expect(seen.check).toEqual({
      schema: "public",
      table: "users",
      primary_key: ["id"],
      write_columns: ["name"],
    });
    const [a] = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, f.admin.id), eq(auditLog.action, "database.write")));
    expect(a?.metadata).toMatchObject({
      stmtKind: "batch",
      statements: 3,
      destructive: false,
      table: "public.users",
    });
    expect(JSON.stringify(a?.metadata)).not.toContain(SECRET);
    expect(JSON.stringify(a?.metadata)).not.toContain("old-1");
  });

  it("quotes identifiers that hold quotes, spaces and unicode", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const res = await raw(f.admin, "POST", `${f.base}/write`, {
      ...body([
        {
          kind: "update",
          key: { 'i"d': "1" },
          changes: [{ column: 'na"me; drop table x', old: null, value: "v" }],
        },
      ]),
      schema: 'sch"ema',
      table: "tåble",
      primaryKey: ['i"d'],
    });
    expect(res.status).toBe(202);
    const seen = await agentAnswers((await latestRequest(f.admin.id)).id, { ms: 1 });
    expect(seen.batch?.[0]?.sql).toBe(
      `UPDATE "sch""ema"."tåble" SET "na""me; drop table x" = $1 WHERE "i""d" = $2 AND "na""me; drop table x"::text IS NOT DISTINCT FROM $3::text`,
    );
    expect(seen.batch?.[0]?.params).toEqual(["v", "1", null]);
  });

  it("rejects bad shapes with 400 and only the field name", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const bads: unknown[] = [
      body([]),
      body([{ kind: "truncate" }]),
      body([upd(1, "x")], { primaryKey: [] }),
      body([upd(1, "x")], { confirm: "typed" }),
      body([{ kind: "update", key: { id: "1" }, changes: [] }]),
      body([{ kind: "delete", key: { id: 7 } }]), // key values are strings
      body([upd(1, "x".repeat(9000))]), // a value over 8 KiB
      body([upd(1, "x")], { schema: "" }),
      body([upd(1, "x")], { table: "t\u0000" }),
      // semantic: an edit of a primary key column, a key that is not the primary key
      body([
        { kind: "update", key: { id: "1" }, changes: [{ column: "id", old: "1", value: "2" }] },
      ]),
      body([{ kind: "delete", key: { other: "1" } }]),
    ];
    for (const b of bads) {
      const res = await raw(f.admin, "POST", `${f.base}/write`, b);
      expect(res.status, JSON.stringify(b).slice(0, 80)).toBe(400);
      expect(res.json.error).toBe("bad_request");
      expect(res.text).not.toContain("xxxx");
    }
    expect(await db().select().from(dbRequests).where(eq(dbRequests.databaseId, f.pgId))).toEqual(
      [],
    );
  });

  it("accepts 50 row edits and refuses 51", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const many = (n: number) => Array.from({ length: n }, (_, i) => upd(i + 1, "x"));
    const over = await raw(f.admin, "POST", `${f.base}/write`, body(many(51)));
    expect(over.status).toBe(400);
    expect(over.json.error).toBe("bad_request");
    expect(await db().select().from(dbRequests).where(eq(dbRequests.databaseId, f.pgId))).toEqual(
      [],
    );
    const ok = await raw(f.admin, "POST", `${f.base}/write`, body(many(50)));
    expect(ok.status).toBe(202);
    const seen = await agentAnswers((await latestRequest(f.admin.id)).id, { ms: 1 });
    expect(seen.batch).toHaveLength(50);
  });
});
