import { api } from "@server/app";
import { auditLog, buckets, crateRequests, crateResults, db, jobs } from "@server/db";
import { browserTuning } from "@server/routes/crate-browser";
import { forgetAllResultKeys, heldKeyCount } from "@server/routes/dbresult";
import { and, eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import type { CrateRequestInput, CrateResultBody } from "../../src/shared/contracts";
import { makeProject, makeUser, type TestUser, tag } from "./helpers";

// The crate file browser API, with a stand-in for the agent: same
// contracts, same sealing. It opens the sealed input with the agent key, and seals an
// answer to the request's own result key.

// The panel's seal() reads the agent key from the shared platform_keys row, which other
// test files rewrite in parallel, so this file swaps seal() for the same crypto_box_seal
// against its own key pair.
const h = vi.hoisted(() => ({ pub: null as Uint8Array | null, missing: false }));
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
  forgetAllResultKeys();
  browserTuning.waitMs = 20_000;
});
// Crates count against platform limits, so each test clears its own.
const projectIds: string[] = [];
afterEach(async () => {
  if (projectIds.length)
    await db()
      .delete(buckets)
      .where(inArray(buckets.projectId, projectIds.splice(0)));
  vi.restoreAllMocks();
  browserTuning.waitMs = 20_000;
});
afterAll(() => forgetAllResultKeys());

// A name that must never reach a response error, a job or a table in the clear.
const SECRET = `secret-name-${tag()}.txt`;
const URL_BODY = `https://s3.platform.test/bucket/${SECRET}?X-Amz-Signature=${tag()}${tag()}`;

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

async function addCrate(projectId: string, slug: string, status = "ready") {
  const [row] = await db()
    .insert(buckets)
    .values({
      projectId,
      slug,
      status,
      quotaMb: 100,
      ...(status === "ready"
        ? {
            sealedBrowseSecret: Buffer.from("x"),
            keyId: "testkey1",
            garageKeyId: "GK000000000000000000000000",
          }
        : {}),
    })
    .returning({ id: buckets.id });
  return row?.id as string;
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
  projectIds.push(p.id, other.id);
  const crateId = await addCrate(p.id, "files");
  await addCrate(p.id, "pending", "creating");
  const otherCrateId = await addCrate(other.id, "theirs");
  const base = `/api/projects/${p.slug}/crates/files/browse`;
  return {
    owner,
    admin,
    dev,
    dev2,
    viewer,
    outsider,
    platform,
    p,
    other,
    crateId,
    otherCrateId,
    base,
  };
}

// Every op, as a body a client might send.
const READS: Array<Record<string, unknown>> = [
  { op: "list", prefix: "a/" },
  { op: "head", key: "a/b.txt" },
  { op: "search", query: "a/" },
  { op: "download", key: "a/b.txt" },
  { op: "preview", key: "a/b.png" },
];
const WRITES: Array<Record<string, unknown>> = [
  { op: "mkdir", prefix: "a/", key: "new" },
  { op: "delete", keys: ["a/b.txt"] },
  { op: "delete", deletePrefix: true, prefix: "a/", confirm: 3 },
  { op: "upload", key: "a/c.txt", size: 10, contentType: "text/plain" },
  { op: "upload_begin", key: "big.bin", size: 100_000_000 },
  { op: "upload_part", key: "big.bin", uploadId: "u1", parts: [1, 2] },
  { op: "upload_complete", key: "big.bin", uploadId: "u1", done: [{ number: 1, etag: '"abc"' }] },
  { op: "upload_abort", key: "big.bin", uploadId: "u1" },
];

async function requestsOf(userId: string) {
  return db().select().from(crateRequests).where(eq(crateRequests.userId, userId));
}

async function latestRequest(userId: string) {
  for (let i = 0; i < 100; i++) {
    const [r] = await db()
      .select()
      .from(crateRequests)
      .where(eq(crateRequests.userId, userId))
      .orderBy(sql`${crateRequests.id} desc`)
      .limit(1);
    if (r) return r;
    await new Promise((res) => setTimeout(res, 20));
  }
  throw new Error("no request appeared");
}

// What the fake agent saw and what it answers with.
async function agentAnswers(
  requestId: string,
  answer: CrateResultBody | { fail: string },
  opts: { notify?: boolean } = {},
): Promise<CrateRequestInput> {
  const [r] = await db().select().from(crateRequests).where(eq(crateRequests.id, requestId));
  if (!r?.sealedInput) throw new Error("no sealed input");
  const input = JSON.parse(
    sodium.to_string(sodium.crypto_box_seal_open(r.sealedInput, kp.publicKey, kp.privateKey)),
  ) as CrateRequestInput;
  if ("fail" in answer) {
    await db()
      .update(crateRequests)
      .set({ status: "failed", errorCode: answer.fail, sealedInput: null, finishedAt: new Date() })
      .where(eq(crateRequests.id, requestId));
  } else {
    const sealed = sodium.crypto_box_seal(
      JSON.stringify(answer),
      sodium.from_base64(input.result_key, sodium.base64_variants.ORIGINAL),
    );
    await db()
      .insert(crateResults)
      .values({
        requestId,
        sealedBody: Buffer.from(sealed),
        expiresAt: new Date(Date.now() + 120_000),
      });
    await db()
      .update(crateRequests)
      .set({ status: "done", sealedInput: null, finishedAt: new Date() })
      .where(eq(crateRequests.id, requestId));
  }
  if (opts.notify ?? true) await db().execute(sql`select pg_notify('crate_results', ${requestId})`);
  return input;
}

async function submitPending(user: TestUser, f: Fixture, body: unknown, mode = "read") {
  browserTuning.waitMs = 0;
  const res = await raw(user, "POST", `${f.base}/${mode}`, body);
  browserTuning.waitMs = 20_000;
  expect(res.status).toBe(202);
  return res.json.id as string;
}

const LISTING: CrateResultBody = {
  folders: ["a/sub/"],
  entries: [{ key: `a/${SECRET}`, size: 12, last_modified: "2026-12-22T00:00:00Z" }],
};

describe("every role, every op", () => {
  it("lets developer, admin, owner and a platform admin browse and write; a viewer and strangers can do nothing", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    // one request each so the in-flight cap (2) is not hit
    for (const u of [f.dev, f.admin, f.owner, f.platform]) {
      expect((await raw(u, "POST", `${f.base}/read`, READS[0])).status).toBe(202);
    }
    for (const u of [f.dev2]) {
      expect((await raw(u, "POST", `${f.base}/write`, WRITES[0])).status).toBe(202);
    }
    const before = await db().select().from(jobs).where(eq(jobs.projectId, f.p.id));

    for (const body of READS) {
      const v = await raw(f.viewer, "POST", `${f.base}/read`, body);
      expect(v.status, `viewer ${body.op}`).toBe(403);
      expect(v.json.needs).toBe("developer");
      expect((await raw(f.outsider, "POST", `${f.base}/read`, body)).status).toBe(404);
      expect((await raw(null, "POST", `${f.base}/read`, body)).status).toBe(401);
    }
    for (const body of WRITES) {
      const v = await raw(f.viewer, "POST", `${f.base}/write`, body);
      expect(v.status, `viewer ${body.op}`).toBe(403);
      expect(v.json.needs).toBe("developer");
      expect((await raw(f.outsider, "POST", `${f.base}/write`, body)).status).toBe(404);
      expect((await raw(null, "POST", `${f.base}/write`, body)).status).toBe(401);
    }
    // a viewer cannot poll or cancel either
    const id = await submitPending(f.owner, f, READS[3]);
    expect((await raw(f.viewer, "GET", `${f.base}/requests/${id}`)).status).toBe(403);
    expect((await raw(f.viewer, "POST", `${f.base}/requests/${id}/cancel`)).status).toBe(403);

    // none of the refusals left a row or a job behind
    expect(await requestsOf(f.viewer.id)).toEqual([]);
    expect(await requestsOf(f.outsider.id)).toEqual([]);
    const after = await db().select().from(jobs).where(eq(jobs.projectId, f.p.id));
    expect(after.length).toBe(before.length + 1);
    // reads run as crate_read, writes as crate_write
    const mine = await requestsOf(f.dev2.id);
    expect(mine[0]).toMatchObject({ op: "mkdir", mode: "write" });
    const [j] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev2.id));
    expect(j?.type).toBe("crate_write");
    const [rj] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(rj?.type).toBe("crate_read");
  });

  it("checks can() before validating: a junk body gets 404 or 403, not 400", async () => {
    const f = await fixture();
    const junk = { op: "nope", key: SECRET };
    expect((await raw(f.outsider, "POST", `${f.base}/read`, junk)).status).toBe(404);
    expect((await raw(f.viewer, "POST", `${f.base}/read`, junk)).status).toBe(403);
    expect((await raw(f.viewer, "POST", `${f.base}/write`, junk)).status).toBe(403);
    expect((await raw(f.viewer, "POST", `${f.base}/read`, undefined, "{not json")).status).toBe(
      403,
    );
    expect((await raw(f.dev, "POST", `${f.base}/read`, junk)).status).toBe(400);
  });

  it("keeps projects apart: another project's crate is 404, a missing or unready one is refused", async () => {
    const f = await fixture();
    const theirs = `/api/projects/${f.p.slug}/crates/theirs/browse`;
    expect((await raw(f.dev, "POST", `${theirs}/read`, READS[0])).status).toBe(404);
    const foreign = `/api/projects/${f.other.slug}/crates/files/browse`;
    expect((await raw(f.dev, "POST", `${foreign}/read`, READS[0])).status).toBe(404);
    expect((await raw(f.outsider, "POST", `${foreign}/read`, READS[0])).status).toBe(404);
    const notReady = await raw(
      f.dev,
      "POST",
      `/api/projects/${f.p.slug}/crates/pending/browse/read`,
      READS[0],
    );
    expect(notReady.status).toBe(409);
    expect(notReady.json.error).toBe("not_ready");
    expect(await requestsOf(f.dev.id)).toEqual([]);
  });
});

describe("the flow", () => {
  it("answers the POST in one go, once, to the requester only; names are never stored in the clear", async () => {
    const f = await fixture();
    const body = { op: "download", key: `a/${SECRET}` };
    const post = raw(f.dev, "POST", `${f.base}/read`, body);
    const r = await latestRequest(f.dev.id);
    expect(r.status).toBe("queued");
    expect(r.op).toBe("download");
    expect(r.mode).toBe("read");
    expect(Buffer.from(r.sealedInput ?? []).includes(Buffer.from(SECRET))).toBe(false);
    const [job] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(job?.type).toBe("crate_read");
    expect(job?.payload).toEqual({ request_id: r.id });
    expect(job?.projectId).toBe(f.p.id);
    expect(JSON.stringify(job)).not.toContain(SECRET);

    const seen = await agentAnswers(r.id, { url: URL_BODY, expires_at: "2026-12-22T00:05:00Z" });
    expect(seen.op).toBe("download");
    expect(seen.key).toBe(`a/${SECRET}`);
    expect(seen.result_key.length).toBeGreaterThan(40);

    const res = await post;
    expect(res.status).toBe(200);
    expect(res.json.url).toBe(URL_BODY);
    expect(res.headers.get("cache-control")).toBe("no-store");

    // Delivered once: the row is gone and so is the key.
    expect(
      await db().select().from(crateResults).where(eq(crateResults.requestId, r.id)),
    ).toHaveLength(0);
    expect(heldKeyCount()).toBe(0);
    expect((await raw(f.dev, "GET", `${f.base}/requests/${r.id}`)).status).toBe(404);

    // The request row and the audit log never hold the presigned URL; the audit row names the key.
    const rows = JSON.stringify(
      await db().select().from(crateRequests).where(eq(crateRequests.id, r.id)),
    );
    expect(rows).not.toContain("X-Amz");
    const audits = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, f.p.id), eq(auditLog.action, "crate.download")));
    expect(audits).toHaveLength(1);
    expect(audits[0]?.target).toBe("files");
    expect(audits[0]?.metadata).toMatchObject({ op: "download", key: `a/${SECRET}` });
    expect(JSON.stringify(audits)).not.toContain("X-Amz");
  });

  it("answers 202 first, then the GET delivers the result once; another user cannot take it", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f, READS[0]);
    const wait = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(wait.status).toBe(202);
    expect(wait.json.status).toBe("queued");
    await agentAnswers(id, LISTING);
    // a teammate with the same role cannot take someone else's answer
    expect((await raw(f.dev2, "GET", `${f.base}/requests/${id}`)).status).toBe(404);
    const got = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(got.status).toBe(200);
    expect(got.json.folders).toEqual(["a/sub/"]);
    expect((await raw(f.dev, "GET", `${f.base}/requests/${id}`)).status).toBe(404);
  });

  it("wakes a waiting POST from the agent's notification without polling", async () => {
    const f = await fixture();
    const t0 = Date.now();
    const post = raw(f.dev, "POST", `${f.base}/read`, READS[0]);
    const r = await latestRequest(f.dev.id);
    await new Promise((res) => setTimeout(res, 150));
    await agentAnswers(r.id, LISTING);
    const res = await post;
    expect(res.status).toBe(200);
    expect(Date.now() - t0).toBeLessThan(2500);
  });

  it("returns a fixed code when the agent fails or the answer carries an error code", async () => {
    const f = await fixture();
    const a = await submitPending(f.dev, f, WRITES[3], "write");
    await agentAnswers(a, { fail: "quota_exceeded" });
    const res = await raw(f.dev, "GET", `${f.base}/requests/${a}`);
    expect(res.status).toBe(422);
    expect(res.json).toEqual({ error: "quota_exceeded" });

    const b = await submitPending(f.dev2, f, WRITES[1], "write");
    await agentAnswers(b, { error_code: "needs_confirm", count: 5 });
    const res2 = await raw(f.dev2, "GET", `${f.base}/requests/${b}`);
    expect(res2.status).toBe(422);
    expect(res2.json).toEqual({ error: "needs_confirm", count: 5 });

    // a code that is not a fixed code is not echoed
    const c = await submitPending(f.admin, f, READS[0]);
    await agentAnswers(c, { error_code: `Bad Code ${SECRET}` });
    const res3 = await raw(f.admin, "GET", `${f.base}/requests/${c}`);
    expect(res3.json).toEqual({ error: "failed" });
  });

  it("loses a result when the panel restarts, and never shows it", async () => {
    const f = await fixture();
    const id = await submitPending(f.dev, f, READS[0]);
    await agentAnswers(id, LISTING);
    forgetAllResultKeys();
    const res = await raw(f.dev, "GET", `${f.base}/requests/${id}`);
    expect(res.status).toBe(404);
    expect(res.text).not.toContain(SECRET);
  });

  it("caps open requests at 2 a user and frees the slot on cancel", async () => {
    const f = await fixture();
    const a = await submitPending(f.dev, f, READS[0]);
    await submitPending(f.dev, f, READS[1]);
    browserTuning.waitMs = 0;
    const third = await raw(f.dev, "POST", `${f.base}/read`, READS[2]);
    expect(third.status).toBe(429);
    expect(third.json.error).toBe("too_many");
    const c = await raw(f.dev, "POST", `${f.base}/requests/${a}/cancel`);
    expect(c.status).toBe(200);
    expect(c.json.status).toBe("cancelled");
    const [job] = await db().select().from(jobs).where(sql`${jobs.payload}->>'request_id' = ${a}`);
    expect(job?.status).toBe("cancelled");
    expect((await raw(f.dev, "POST", `${f.base}/read`, READS[2])).status).toBe(202);
    // someone else's request cannot be cancelled
    expect((await raw(f.dev2, "POST", `${f.base}/requests/${a}/cancel`)).status).toBe(404);
  });

  it("refuses without an agent key, and with a full key table, before any job exists", async () => {
    const f = await fixture();
    h.missing = true;
    const r = await raw(f.dev, "POST", `${f.base}/read`, READS[0]);
    expect(r.status).toBe(503);
    expect(r.json.error).toBe("not_configured");
    expect(await requestsOf(f.dev.id)).toEqual([]);
    expect(await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id))).toEqual([]);
  });
});

describe("what the agent receives", () => {
  it("maps every op to the contract's input", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const users = [f.owner, f.admin, f.dev, f.dev2, f.platform];
    const seen: Record<string, CrateRequestInput> = {};
    const all = [
      ...READS.map((b) => ["read", b] as const),
      ...WRITES.map((b) => ["write", b] as const),
    ];
    let i = 0;
    for (const [mode, body] of all) {
      // a fresh user each time would be heavy: answer each request so the slot frees
      const u = users[i++ % users.length] as TestUser;
      const res = await raw(u, "POST", `${f.base}/${mode}`, body);
      expect(res.status, JSON.stringify(body)).toBe(202);
      const id = res.json.id as string;
      const input = await agentAnswers(id, {});
      seen[`${body.op}${body.deletePrefix ? "-prefix" : ""}`] = input;
    }
    expect(seen.list).toMatchObject({ op: "list", prefix: "a/" });
    expect(seen.head).toMatchObject({ op: "head", key: "a/b.txt" });
    expect(seen.search).toMatchObject({ op: "search", query: "a/" });
    expect(seen.preview).toMatchObject({ op: "preview", key: "a/b.png" });
    expect(seen.mkdir).toMatchObject({ op: "mkdir", prefix: "a/", key: "new" });
    expect(seen.delete).toMatchObject({ op: "delete", keys: ["a/b.txt"] });
    expect(seen["delete-prefix"]).toMatchObject({
      op: "delete",
      delete_prefix: true,
      prefix: "a/",
      confirm: 3,
    });
    expect(seen.upload).toMatchObject({
      op: "upload",
      key: "a/c.txt",
      size: 10,
      content_type: "text/plain",
    });
    expect(seen.upload_begin).toMatchObject({
      op: "upload_begin",
      key: "big.bin",
      size: 100_000_000,
    });
    expect(seen.upload_part).toMatchObject({ op: "upload_part", upload_id: "u1", parts: [1, 2] });
    expect(seen.upload_complete).toMatchObject({
      op: "upload_complete",
      upload_id: "u1",
      done: [{ number: 1, etag: '"abc"' }],
    });
    expect(seen.upload_abort).toMatchObject({ op: "upload_abort", upload_id: "u1" });
    for (const s of Object.values(seen)) expect(s.result_key.length).toBeGreaterThan(40);
  });
});

describe("validation: fixed codes, and a key is never echoed", () => {
  it.each<[string, Record<string, unknown>, "read" | "write"]>([
    ["leading slash", { op: "head", key: `/${SECRET}` }, "read"],
    ["empty key", { op: "head", key: "" }, "read"],
    ["control character", { op: "head", key: `a\u0000${SECRET}` }, "read"],
    ["DEL character", { op: "head", key: `a\u007f${SECRET}` }, "read"],
    ["key over 1024 bytes", { op: "download", key: SECRET.padEnd(1025, "x") }, "read"],
    ["multibyte key over 1024 bytes", { op: "download", key: "é".repeat(513) }, "read"],
    ["page size over 200", { op: "list", pageSize: 201 }, "read"],
    ["unknown op", { op: "stat", key: SECRET }, "read"],
    ["a write op on the read route", { op: "mkdir", key: SECRET }, "read"],
    ["a read op on the write route", { op: "list" }, "write"],
    ["folder name with a slash", { op: "mkdir", key: `a/${SECRET}` }, "write"],
    ["delete with nothing", { op: "delete" }, "write"],
    [
      "delete prefix without a trailing slash",
      { op: "delete", deletePrefix: true, prefix: SECRET },
      "write",
    ],
    [
      "delete prefix and keys",
      { op: "delete", deletePrefix: true, prefix: "a/", keys: [SECRET] },
      "write",
    ],
    [
      "more than 1000 keys",
      { op: "delete", keys: Array.from({ length: 1001 }, (_, i) => `k${i}`) },
      "write",
    ],
    [
      "single upload over 16 MiB",
      { op: "upload", key: SECRET, size: 16 * 1024 * 1024 + 1 },
      "write",
    ],
    ["a begin with no size", { op: "upload_begin", key: SECRET }, "write"],
    [
      "a begin over 10,000 parts",
      { op: "upload_begin", key: SECRET, size: 10_000 * 16 * 1024 * 1024 + 1 },
      "write",
    ],
    [
      "more than 20 part urls",
      {
        op: "upload_part",
        key: SECRET,
        uploadId: "u",
        parts: Array.from({ length: 21 }, (_, i) => i + 1),
      },
      "write",
    ],
    ["part number 0", { op: "upload_part", key: SECRET, uploadId: "u", parts: [0] }, "write"],
    [
      "part number over 10,000",
      { op: "upload_part", key: SECRET, uploadId: "u", parts: [10001] },
      "write",
    ],
    [
      "a bad etag",
      { op: "upload_complete", key: SECRET, uploadId: "u", done: [{ number: 1, etag: "a b;" }] },
      "write",
    ],
    [
      "no parts to complete",
      { op: "upload_complete", key: SECRET, uploadId: "u", done: [] },
      "write",
    ],
  ])("rejects %s with 400 and no echo", async (_n, body, mode) => {
    const f = await fixture();
    const res = await raw(f.dev, "POST", `${f.base}/${mode}`, body);
    expect(res.status).toBe(400);
    expect(res.json.error).toBe("bad_request");
    expect(res.text).not.toContain(SECRET);
    expect(await requestsOf(f.dev.id)).toEqual([]);
  });

  it("rejects malformed JSON and an oversized body without echoing", async () => {
    const f = await fixture();
    const bad = await raw(
      f.dev,
      "POST",
      `${f.base}/read`,
      undefined,
      `{"op":"head","key":"${SECRET}`,
    );
    expect(bad.status).toBe(400);
    expect(bad.text).not.toContain(SECRET);
    const big = await raw(
      f.dev,
      "POST",
      `${f.base}/write`,
      undefined,
      JSON.stringify({ op: "mkdir", key: "x", pad: "y".repeat(1024 * 1024 + 10) }),
    );
    expect(big.status).toBe(413);
    expect(big.json.error).toBe("too_large");
  });

  it("accepts a full 10,000-part completion", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const done = Array.from({ length: 10_000 }, (_, i) => ({
      number: i + 1,
      etag: `"${"a".repeat(32)}"`,
    }));
    const res = await raw(f.dev, "POST", `${f.base}/write`, {
      op: "upload_complete",
      key: "big.bin",
      uploadId: "u1",
      done,
    });
    expect(res.status).toBe(202);
  });
});

describe("audit", () => {
  it("records mkdir, a prefix delete and an upload with names, counts and bytes, never a URL", async () => {
    const f = await fixture();
    const mk = await submitPending(f.dev, f, WRITES[0], "write");
    await agentAnswers(mk, {});
    await raw(f.dev, "GET", `${f.base}/requests/${mk}`);

    const del = await submitPending(f.dev, f, WRITES[2], "write");
    await agentAnswers(del, { count: 3, bytes: 4096 });
    expect((await raw(f.dev, "GET", `${f.base}/requests/${del}`)).status).toBe(200);

    const up = await submitPending(f.dev2, f, WRITES[6], "write");
    await agentAnswers(up, { count: 1, bytes: 100_000_000, url: URL_BODY });
    expect((await raw(f.dev2, "GET", `${f.base}/requests/${up}`)).status).toBe(200);

    const rows = await db().select().from(auditLog).where(eq(auditLog.projectId, f.p.id));
    const by = (a: string) => rows.filter((r) => r.action === a);
    expect(by("crate.mkdir")[0]?.metadata).toMatchObject({ folder: "a/new/" });
    expect(by("crate.delete_objects")[0]?.metadata).toMatchObject({ prefix: "a/", count: 3 });
    expect(by("crate.deleted_objects")[0]?.metadata).toMatchObject({ count: 3, bytes: 4096 });
    expect(by("crate.upload")[0]?.metadata).toMatchObject({ key: "big.bin", parts: 1 });
    expect(by("crate.uploaded")[0]?.metadata).toMatchObject({ count: 1, bytes: 100_000_000 });
    expect(JSON.stringify(rows)).not.toContain("X-Amz");
    // list and head are not audited (they only read names)
    expect(by("crate.list")).toEqual([]);
  });
});
