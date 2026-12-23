import { api } from "@server/app";
import {
  accessRules,
  appRuntimeEvents,
  apps,
  auditLog,
  databases,
  db,
  githubInstallations,
  githubRepos,
  jobs,
  memberships,
  obsRequests,
  obsResults,
  sessions,
} from "@server/db";
import { forgetAllResultKeys, heldKeyCount } from "@server/obs/resultkeys";
import { obsTuning, resetObsCaches } from "@server/routes/obs";
import { and, eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import type {
  ObsLogsResult,
  ObsMetricsResult,
  ObsRequestInput,
  ObsTailBatch,
} from "../../src/shared/contracts";
import { makeProject, makeUser, type TestUser, tag } from "./helpers";

// A stand-in for the agent: same contracts, same sealing. It opens the sealed
// input with the agent key and seals an answer to the request's own result key.
// seal() reads the agent key from the shared platform_keys row, which other test
// files rewrite, so this file swaps it for the same crypto_box_seal against its
// own key pair.
const h = vi.hoisted(() => ({ pub: null as Uint8Array | null }));
vi.mock("@server/seal", async () => {
  const { default: sodium } = await import("libsodium-wrappers");
  const { ApiError } = await import("@server/rules");
  return {
    AGENT_KEY_NAME: "agent-secrets",
    resetKeyCache: () => {},
    seal: async (plain: string) => {
      await sodium.ready;
      if (!h.pub) throw new ApiError(503, "agent_key_missing");
      return { sealed: sodium.crypto_box_seal(plain, h.pub), keyId: "testkey1" };
    },
  };
});

let kp: { publicKey: Uint8Array; privateKey: Uint8Array };
beforeAll(async () => {
  await sodium.ready;
  kp = sodium.crypto_box_keypair();
});

const SEARCH = `needle-${tag()}-text`;
const ORIG = { ...obsTuning };
beforeEach(() => {
  h.pub = kp.publicKey;
  forgetAllResultKeys();
  resetObsCaches();
  Object.assign(obsTuning, ORIG);
});

// Rows are cleaned up through the projects' cascade; databases are counted
// platform-wide by another file's limits, so each test removes its own.
const madeDbs: string[] = [];
afterEach(async () => {
  Object.assign(obsTuning, ORIG);
  vi.restoreAllMocks();
  if (madeDbs.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, madeDbs.splice(0)));
  // Tail limits are platform-wide (10): leave none open.
  await db().delete(obsRequests).where(eq(obsRequests.kind, "tail"));
});
afterAll(async () => {
  await db().delete(obsRequests);
});

async function raw(
  user: Pick<TestUser, "cookie"> | null,
  method: string,
  path: string,
  body?: unknown,
  headers: Record<string, string> = {},
) {
  const hd: Record<string, string> = { origin: process.env.BETTER_AUTH_URL ?? "", ...headers };
  if (user?.cookie) hd.cookie = user.cookie;
  if (body !== undefined) hd["content-type"] = "application/json";
  const res = await api.request(path, {
    method,
    headers: hd,
    body: body === undefined ? undefined : JSON.stringify(body),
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

async function addApp(projectId: string, slug: string) {
  const rid = () => Math.floor(Math.random() * 2_000_000_000);
  const instId = rid();
  await db()
    .insert(githubInstallations)
    .values({ installationId: instId, accountLogin: `acct-${instId}`, accountType: "User" });
  const repoId = rid();
  await db()
    .insert(githubRepos)
    .values({
      repoId,
      installationId: instId,
      fullName: `acct/r-${repoId}`,
      private: true,
      defaultBranch: "main",
    });
  const [row] = await db()
    .insert(apps)
    .values({ projectId, slug, name: "Web", repoId, productionBranch: "main" })
    .returning({ id: apps.id });
  if (!row) throw new Error("app insert failed");
  return row.id;
}

async function addDb(projectId: string, slug: string) {
  const [row] = await db()
    .insert(databases)
    .values({
      projectId,
      slug,
      kind: "postgres",
      version: "18",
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
  madeDbs.push(row.id);
  return row.id;
}

type Fixture = Awaited<ReturnType<typeof fixture>>;
async function fixture() {
  const owner = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const platform = await makeUser({ admin: true });
  const p = await makeProject([
    [owner, "owner"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  const other = await makeProject([[outsider, "owner"]]);
  const appSlug = `web-${tag()}`;
  const theirSlug = `theirs-${tag()}`;
  const appId = await addApp(p.id, appSlug);
  const dbId = await addDb(p.id, "main");
  const otherAppId = await addApp(other.id, theirSlug);
  const otherDbId = await addDb(other.id, "theirs");
  const A = `/api/projects/${p.slug}/apps/${appSlug}`;
  const D = `/api/projects/${p.slug}/databases/main`;
  return {
    theirSlug,
    owner,
    dev,
    viewer,
    outsider,
    platform,
    p,
    other,
    appId,
    dbId,
    otherAppId,
    otherDbId,
    A,
    D,
  };
}

async function latestRequest(userId: string, kind: string) {
  for (let i = 0; i < 100; i++) {
    const [r] = await db()
      .select()
      .from(obsRequests)
      .where(and(eq(obsRequests.userId, userId), eq(obsRequests.kind, kind)))
      .orderBy(sql`${obsRequests.id} desc`)
      .limit(1);
    if (r) return r;
    await new Promise((res) => setTimeout(res, 20));
  }
  throw new Error("no request appeared");
}

function openInput(sealed: Uint8Array | null): ObsRequestInput {
  if (!sealed) throw new Error("no sealed input");
  return JSON.parse(
    sodium.to_string(sodium.crypto_box_seal_open(sealed, kp.publicKey, kp.privateKey)),
  ) as ObsRequestInput;
}

// The agent answers a query: claim, open and null the input, seal to the result key.
async function agentAnswers(
  requestId: string,
  answer: ObsLogsResult | ObsMetricsResult | { fail: string },
): Promise<ObsRequestInput> {
  const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, requestId));
  const input = openInput(r?.sealedInput ?? null);
  if ("fail" in answer) {
    await db()
      .update(obsRequests)
      .set({ status: "failed", errorCode: answer.fail, sealedInput: null, finishedAt: new Date() })
      .where(eq(obsRequests.id, requestId));
  } else {
    await db()
      .insert(obsResults)
      .values({
        requestId,
        sealedBody: Buffer.from(
          sodium.crypto_box_seal(
            JSON.stringify(answer),
            sodium.from_base64(input.result_key, sodium.base64_variants.ORIGINAL),
          ),
        ),
        expiresAt: new Date(Date.now() + 120_000),
      });
    await db()
      .update(obsRequests)
      .set({ status: "done", sealedInput: null, finishedAt: new Date() })
      .where(eq(obsRequests.id, requestId));
  }
  await db().execute(sql`select pg_notify('obs_results', ${requestId})`);
  return input;
}

// The agent writes one sealed tail batch.
async function agentBatch(requestId: string, body: ObsTailBatch, key: string) {
  await db()
    .insert(obsResults)
    .values({
      requestId,
      seq: body.seq,
      sealedBody: Buffer.from(
        sodium.crypto_box_seal(
          JSON.stringify(body),
          sodium.from_base64(key, sodium.base64_variants.ORIGINAL),
        ),
      ),
      expiresAt: new Date(Date.now() + 60_000),
    });
  await db().execute(sql`select pg_notify('obs_results', ${requestId})`);
}

async function claimTail(requestId: string): Promise<string> {
  const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, requestId));
  const input = openInput(r?.sealedInput ?? null);
  await db()
    .update(obsRequests)
    .set({ status: "running", startedAt: new Date(), sealedInput: null })
    .where(eq(obsRequests.id, requestId));
  return input.result_key;
}

const LOGS: ObsLogsResult = {
  lines: [{ ts: "2026-12-08T10:00:00.000000000Z", stream: "stdout", text: `hello ${SEARCH}` }],
};
const METRICS: ObsMetricsResult = {
  start: 1,
  step: 30,
  // tygo types a missing point as undefined; on the wire it is null (a gap)
  series: [{ name: "cpu", unit: "cores", points: [0.1, null, 0.3] as (number | undefined)[] }],
};

// ---- SSE reading -------------------------------------------------------------------------

type Ev = { id?: string; event?: string; data: string };
async function openStream(user: TestUser, path: string, lastEventId?: string) {
  const res = await api.request(path, {
    headers: {
      origin: process.env.BETTER_AUTH_URL ?? "",
      cookie: user.cookie,
      ...(lastEventId ? { "last-event-id": lastEventId } : {}),
    },
  });
  const reader = res.body?.getReader();
  const dec = new TextDecoder();
  let buf = "";
  const next = async (ms = 4000): Promise<Ev | null> => {
    const deadline = Date.now() + ms;
    for (;;) {
      const i = buf.indexOf("\n\n");
      if (i >= 0) {
        const chunk = buf.slice(0, i);
        buf = buf.slice(i + 2);
        if (chunk.startsWith(":")) continue; // keepalive
        const ev: Ev = { data: "" };
        for (const line of chunk.split("\n")) {
          if (line.startsWith("id:")) ev.id = line.slice(3).trim();
          else if (line.startsWith("event:")) ev.event = line.slice(6).trim();
          else if (line.startsWith("data:")) ev.data += line.slice(5).trim();
        }
        return ev;
      }
      if (!reader) return null;
      const left = deadline - Date.now();
      if (left <= 0) return null;
      const got = await Promise.race([
        reader.read(),
        new Promise<null>((r) => setTimeout(() => r(null), left)),
      ]);
      if (got === null) return null;
      if (got.done) return null;
      buf += dec.decode(got.value);
    }
  };
  return { res, next, close: () => reader?.cancel().catch(() => {}) };
}

async function startTail(user: TestUser, base: string) {
  const res = await raw(user, "POST", `${base}/logs/tail`);
  expect(res.status).toBe(201);
  const id = res.json.id as string;
  const key = await claimTail(id);
  return { id, key };
}

// ---- tests ---------------------------------------------------------------------------------

describe("who may do what", () => {
  it("lets a viewer read app logs and metrics but not a database's logs, tail or crash lines", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const app = await raw(f.viewer, "POST", `${f.A}/logs/query`, { range: "1h" });
    expect(app.status).toBe(202);
    expect((await raw(f.viewer, "POST", `${f.A}/metrics/query`, { range: "1h" })).status).toBe(202);
    expect((await raw(f.viewer, "POST", `${f.D}/metrics/query`, { range: "1h" })).status).toBe(202);

    const dbLogs = await raw(f.viewer, "POST", `${f.D}/logs/query`, { range: "1h" });
    expect(dbLogs.status).toBe(403);
    expect(dbLogs.json.needs).toBe("developer");
    expect((await raw(f.viewer, "POST", `${f.D}/logs/tail`)).status).toBe(403);
    expect(
      (await raw(f.viewer, "GET", `${f.D}/logs/tail/${crypto.randomUUID()}/stream`)).status,
    ).toBe(403);
    expect((await raw(f.viewer, "GET", `${f.D}/crashes`)).status).toBe(200);
    // the viewer's database logs left no request behind
    const rows = await db()
      .select()
      .from(obsRequests)
      .where(and(eq(obsRequests.userId, f.viewer.id), eq(obsRequests.databaseId, f.dbId)));
    expect(rows.map((r) => r.kind)).toEqual(["metrics"]);
  });

  it("lets a developer, owner and platform admin do everything", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    for (const u of [f.dev, f.owner, f.platform]) {
      expect((await raw(u, "POST", `${f.D}/logs/query`, { range: "1h" })).status).toBe(202);
      expect((await raw(u, "POST", `${f.A}/logs/query`, { range: "1h" })).status).toBe(202);
      const t = await raw(u, "POST", `${f.D}/logs/tail`);
      expect(t.status).toBe(201);
      await raw(u, "DELETE", `${f.D}/logs/tail/${t.json.id}`);
    }
  });

  it("answers 404 for a non-member, for another project's target and for a missing one", async () => {
    const f = await fixture();
    for (const u of [f.outsider]) {
      for (const path of [
        `${f.A}/logs/query`,
        `${f.A}/metrics/query`,
        `${f.D}/logs/query`,
        `${f.D}/metrics/query`,
        `${f.A}/logs/tail`,
        `${f.D}/logs/tail`,
      ]) {
        expect((await raw(u, "POST", path, { range: "1h" })).status).toBe(404);
      }
      expect((await raw(u, "GET", `${f.A}/crashes`)).status).toBe(404);
    }
    // A member of the project naming another project's app or database by slug: the
    // slug is resolved inside THEIR project, so it is simply not found.
    const other = `/api/projects/${f.p.slug}`;
    expect(
      (await raw(f.dev, "POST", `${other}/apps/${f.theirSlug}/logs/query`, { range: "1h" })).status,
    ).toBe(404);
    expect(
      (await raw(f.dev, "POST", `${other}/databases/theirs/logs/query`, { range: "1h" })).status,
    ).toBe(404);
    expect((await raw(f.dev, "POST", `${other}/apps/nope/logs/tail`)).status).toBe(404);
    expect((await raw(f.dev, "GET", `${other}/databases/nope/crashes`)).status).toBe(404);
    // and the other project's real slug, from this project's member
    const theirs = `/api/projects/${f.other.slug}/apps/${f.theirSlug}/logs/query`;
    expect((await raw(f.dev, "POST", theirs, { range: "1h" })).status).toBe(404);
    expect((await raw(null, "POST", `${f.A}/logs/query`, { range: "1h" })).status).toBe(401);
  });

  it("checks can() before validating", async () => {
    const f = await fixture();
    const junk = { range: "nope", search: "a\nb" };
    expect((await raw(f.outsider, "POST", `${f.A}/logs/query`, junk)).status).toBe(404);
    expect((await raw(f.viewer, "POST", `${f.D}/logs/query`, junk)).status).toBe(403);
  });
});

describe("validation", () => {
  it("refuses a bad range, a long or control-character search, and both range and window", async () => {
    const f = await fixture();
    const bad = async (body: unknown) => {
      const res = await raw(f.dev, "POST", `${f.A}/logs/query`, body);
      expect(res.status).toBe(400);
      expect(res.json.error).toBe("bad_request");
      return res;
    };
    await bad({ range: "2h" });
    await bad({});
    await bad({ range: "1h", search: "x".repeat(201) });
    await bad({ range: "1h", search: "" });
    for (const c of ["\n", "\t", "\u0000", "\u007f", "\u0085"]) {
      const res = await bad({ range: "1h", search: `qq${c}zz` });
      expect(res.text).not.toMatch(/qq|zz/);
    }
    await bad({ range: "1h", from: "2026-12-01T00:00:00Z", to: "2026-12-02T00:00:00Z" });
    await bad({ from: "2026-12-01T00:00:00Z" });
    await bad({ from: "2026-12-02T00:00:00Z", to: "2026-12-01T00:00:00Z" });
    await bad({ from: "2026-01-01T00:00:00Z", to: "2026-12-01T00:00:00Z" });
    await bad({ range: "1h", stream: "both" });
    await bad({ range: "1h", extra: 1 });
    const metrics = await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "30d" });
    expect(metrics.status).toBe(400);
    const junkJson = await api.request(`${f.A}/logs/query`, {
      method: "POST",
      headers: {
        origin: process.env.BETTER_AUTH_URL ?? "",
        cookie: f.dev.cookie,
        "content-type": "application/json",
      },
      body: "{not json",
    });
    expect(junkJson.status).toBe(400);
    // no 200-character search is refused, 200 is the longest allowed
    obsTuning.waitMs = 0;
    expect(
      (await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h", search: "x".repeat(200) }))
        .status,
    ).toBe(202);
    // a window is fine
    expect(
      (
        await raw(f.dev, "POST", `${f.A}/logs/query`, {
          from: "2026-12-07T10:00:00Z",
          to: "2026-12-07T10:30:00Z",
        })
      ).status,
    ).toBe(202);
  });
});

describe("history", () => {
  it("seals the whole input, keeps the search out of every column, and delivers once to the requester", async () => {
    const f = await fixture();
    const post = raw(f.dev, "POST", `${f.A}/logs/query`, {
      range: "6h",
      search: SEARCH,
      case_sensitive: true,
      stream: "stderr",
      cursor: "cursor-abc",
    });
    const r = await latestRequest(f.dev.id, "logs");
    expect(r.status).toBe("queued");
    expect(r.appId).toBe(f.appId);
    expect(r.databaseId).toBeNull();

    // Nothing the user typed is in any plaintext column, the job or the audit rows.
    const dump = JSON.stringify({
      r: { ...r, sealedInput: undefined },
      jobs: await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id)),
      audit: await db().select().from(auditLog).where(eq(auditLog.actorId, f.dev.id)),
    });
    // (the audit row may carry the preset range label: "has_search and range only")
    for (const needle of [SEARCH, "cursor-abc", "stderr", "case_sensitive"]) {
      expect(dump).not.toContain(needle);
    }
    expect(Buffer.from(r.sealedInput ?? []).includes(Buffer.from(SEARCH))).toBe(false);

    const [job] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(job?.type).toBe("logs_query");
    expect(job?.payload).toEqual({ request_id: r.id });
    expect(job?.projectId).toBe(f.p.id);

    const seen = await agentAnswers(r.id, LOGS);
    expect(seen.search).toBe(SEARCH);
    expect(seen.range).toBe("6h");
    expect(seen.case_sensitive).toBe(true);
    expect(seen.stream).toBe("stderr");
    expect(seen.cursor).toBe("cursor-abc");
    expect(seen.result_key.length).toBeGreaterThan(40);

    const res = await post;
    expect(res.status).toBe(200);
    expect((res.json as unknown as ObsLogsResult).lines[0]?.text).toContain(SEARCH);
    expect(res.headers.get("cache-control")).toBe("no-store");
    // the answer never carries the input, a key or sealed bytes
    expect(res.text).not.toContain(seen.result_key);
    expect(res.text).not.toContain("sealed");
    // delivered once: row and key are gone
    expect(await db().select().from(obsResults).where(eq(obsResults.requestId, r.id))).toHaveLength(
      0,
    );
    expect(heldKeyCount()).toBe(0);
    expect((await raw(f.dev, "GET", `${f.A}/logs/query/${r.id}`)).status).toBe(404);
  });

  it("answers 202 first, then a poll by the requester delivers it; nobody else can", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const first = await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h", search: SEARCH });
    expect(first.status).toBe(202);
    const id = first.json.id as string;
    expect((await raw(f.dev, "GET", `${f.A}/logs/query/${id}`)).status).toBe(202);
    await agentAnswers(id, LOGS);
    // another member, with the right role, cannot take it
    expect((await raw(f.owner, "GET", `${f.A}/logs/query/${id}`)).status).toBe(404);
    expect((await raw(f.outsider, "GET", `${f.A}/logs/query/${id}`)).status).toBe(404);
    // a poll through a different target path is not found either
    expect((await raw(f.dev, "GET", `${f.D}/logs/query/${id}`)).status).toBe(404);
    const got = await raw(f.dev, "GET", `${f.A}/logs/query/${id}`);
    expect(got.status).toBe(200);
    expect((await raw(f.dev, "GET", `${f.A}/logs/query/${id}`)).status).toBe(404);
  });

  it("checks the role again when it is read: a lost role cannot take its answer", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const first = await raw(f.viewer, "POST", `${f.A}/logs/query`, { range: "1h" });
    const id = first.json.id as string;
    await agentAnswers(id, LOGS);
    await db().delete(memberships).where(eq(memberships.userId, f.viewer.id));
    expect((await raw(f.viewer, "GET", `${f.A}/logs/query/${id}`)).status).toBe(404);
  });

  it("returns the fixed code of a failed request, never a message", async () => {
    const f = await fixture();
    const post = raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h" });
    const r = await latestRequest(f.dev.id, "logs");
    await agentAnswers(r.id, { fail: "backend_unavailable" });
    const res = await post;
    expect(res.status).toBe(422);
    expect(res.json).toEqual({ error: "backend_unavailable" });
  });

  it("answers 503 not_configured when the agent has no key, and queues nothing", async () => {
    const f = await fixture();
    h.pub = null;
    const res = await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h" });
    expect(res.status).toBe(503);
    expect(res.json.error).toBe("not_configured");
    expect(
      await db().select().from(obsRequests).where(eq(obsRequests.userId, f.dev.id)),
    ).toHaveLength(0);
    expect(heldKeyCount()).toBe(0);
  });

  it("is a lost answer, not a leak, after a panel restart", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const id = (await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h" })).json.id as string;
    await agentAnswers(id, LOGS);
    forgetAllResultKeys();
    expect((await raw(f.dev, "GET", `${f.A}/logs/query/${id}`)).status).toBe(404);
  });

  it("coalesces identical requests within 2 seconds into one request", async () => {
    const f = await fixture();
    const body = { range: "1h", search: SEARCH };
    const a = raw(f.dev, "POST", `${f.A}/logs/query`, body);
    const b = raw(f.dev, "POST", `${f.A}/logs/query`, body);
    const r = await latestRequest(f.dev.id, "logs");
    await new Promise((res) => setTimeout(res, 150));
    await agentAnswers(r.id, LOGS);
    expect((await a).status).toBe(200);
    expect((await b).status).toBe(200);
    expect(
      await db().select().from(obsRequests).where(eq(obsRequests.userId, f.dev.id)),
    ).toHaveLength(1);
    // a different search is its own request
    obsTuning.waitMs = 0;
    await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h", search: "other" });
    expect(
      await db().select().from(obsRequests).where(eq(obsRequests.userId, f.dev.id)),
    ).toHaveLength(2);
  });

  it("cancels a queued request when its client goes away, and on DELETE", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const id = (await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h" })).json.id as string;
    expect((await raw(f.owner, "DELETE", `${f.A}/logs/query/${id}`)).status).toBe(404);
    const del = await raw(f.dev, "DELETE", `${f.A}/logs/query/${id}`);
    expect(del.status).toBe(200);
    const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
    expect(r?.status).toBe("cancelled");
    expect(r?.sealedInput).toBeNull();
    expect(heldKeyCount()).toBe(0);
  });

  it("limits a user to 30 requests a minute", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    await db()
      .insert(obsRequests)
      .values(
        Array.from({ length: 30 }, () => ({
          projectId: f.p.id,
          appId: f.appId,
          userId: f.dev.id,
          kind: "metrics",
          status: "done",
        })),
      );
    const res = await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h" });
    expect(res.status).toBe(429);
    expect(res.json.error).toBe("rate_limited");
    expect((await raw(f.viewer, "POST", `${f.A}/logs/query`, { range: "1h" })).status).toBe(202);
  });

  it("audits tail starts, and a query at most once per user and target in 10 minutes, with no text", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const first = await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "1h", search: SEARCH });
    await raw(f.dev, "POST", `${f.A}/logs/query`, { range: "6h", search: `${SEARCH}2` });
    // at most 2 queries open at once: the first is cancelled, as a new search would do
    await raw(f.dev, "DELETE", `${f.A}/logs/query/${first.json.id}`);
    await raw(f.dev, "POST", `${f.D}/logs/query`, { range: "1h" });
    const t = await raw(f.dev, "POST", `${f.A}/logs/tail`);
    const rows = await db().select().from(auditLog).where(eq(auditLog.actorId, f.dev.id));
    const q = rows.filter((r) => r.action === "logs.query");
    expect(q).toHaveLength(2); // one per target
    expect(rows.filter((r) => r.action === "logs.tail")).toHaveLength(1);
    expect(JSON.stringify(rows)).not.toContain(SEARCH);
    expect(q.find((r) => (r.metadata as { kind: string }).kind === "app")?.metadata).toMatchObject({
      has_search: true,
      range: "1h",
    });
    await raw(f.dev, "DELETE", `${f.A}/logs/tail/${t.json.id}`);
  });
});

describe("open queries per user", () => {
  const body = (i: number) => ({ range: "1h", search: `s${i}-${SEARCH}` });

  it("allows 2 open logs queries and answers 429 too_many_open for the 3rd", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(1))).status).toBe(202);
    expect((await raw(f.dev, "POST", `${f.D}/logs/query`, body(2))).status).toBe(202);
    const third = await raw(f.dev, "POST", `${f.A}/logs/query`, body(3));
    expect(third.status).toBe(429);
    expect(third.json.error).toBe("too_many_open");
    expect(heldKeyCount()).toBe(2);
    // Another user is not affected, and a metrics query has its own count.
    expect((await raw(f.viewer, "POST", `${f.A}/logs/query`, body(4))).status).toBe(202);
    expect((await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "1h" })).status).toBe(202);
  });

  it("allows 3 open metrics queries and refuses the 4th", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    for (const range of ["1h", "24h", "7d"]) {
      expect((await raw(f.dev, "POST", `${f.A}/metrics/query`, { range })).status).toBe(202);
    }
    const fourth = await raw(f.dev, "POST", `${f.D}/metrics/query`, { range: "1h" });
    expect(fourth.status).toBe(429);
    expect(fourth.json.error).toBe("too_many_open");
  });

  it("frees the slot on cancel, even when the agent never picks the request up or is mid-run", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const a = (await raw(f.dev, "POST", `${f.A}/logs/query`, body(1))).json.id as string;
    const b = (await raw(f.dev, "POST", `${f.A}/logs/query`, body(2))).json.id as string;
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(3))).status).toBe(429);
    // queued: DELETE cancels it at once
    expect((await raw(f.dev, "DELETE", `${f.A}/logs/query/${a}`)).status).toBe(200);
    // running: DELETE only asks (status stays running until the agent stops), but the slot is free
    await db().update(obsRequests).set({ status: "running" }).where(eq(obsRequests.id, b));
    expect((await raw(f.dev, "DELETE", `${f.A}/logs/query/${b}`)).status).toBe(202);
    const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, b));
    expect(r?.status).toBe("running");
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(5))).status).toBe(202);
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(6))).status).toBe(202);
  });

  it("frees the slot when the answer is delivered", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const a = (await raw(f.dev, "POST", `${f.A}/logs/query`, body(1))).json.id as string;
    await raw(f.dev, "POST", `${f.A}/logs/query`, body(2));
    await agentAnswers(a, LOGS);
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(3))).status).toBe(202);
  });

  it("does not let stale queued rows lock a user out", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const old = new Date(Date.now() - 10 * 60_000);
    await db()
      .insert(obsRequests)
      .values(
        ["queued", "running"].map((status) => ({
          projectId: f.p.id,
          appId: f.appId,
          userId: f.dev.id,
          kind: "logs",
          status,
          createdAt: old,
        })),
      );
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(1))).status).toBe(202);
  });

  it("holds under parallel requests", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    const res = await Promise.all(
      [1, 2, 3, 4, 5, 6].map((i) => raw(f.dev, "POST", `${f.A}/logs/query`, body(i))),
    );
    expect(res.filter((r) => r.status === 202)).toHaveLength(2);
    expect(res.filter((r) => r.status === 429)).toHaveLength(4);
    const open = await db()
      .select()
      .from(obsRequests)
      .where(and(eq(obsRequests.userId, f.dev.id), eq(obsRequests.status, "queued")));
    expect(open).toHaveLength(2);
  });

  it("does not count tails, and a normal page (3 metrics, a search replaced by a new one) fits", async () => {
    const f = await fixture();
    obsTuning.waitMs = 0;
    for (let i = 0; i < 3; i++)
      expect((await raw(f.dev, "POST", `${f.A}/logs/tail`)).status).toBe(201);
    // overview stats (24h) + a panel switching range: old + new
    expect((await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "24h" })).status).toBe(202);
    const old = (await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "1h" })).json
      .id as string;
    await raw(f.dev, "DELETE", `${f.A}/metrics/query/${old}`);
    expect((await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "7d" })).status).toBe(202);
    expect((await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "1h" })).status).toBe(202);
    // a search replaced by another
    const s1 = (await raw(f.dev, "POST", `${f.A}/logs/query`, body(1))).json.id as string;
    await raw(f.dev, "DELETE", `${f.A}/logs/query/${s1}`);
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(2))).status).toBe(202);
    expect((await raw(f.dev, "POST", `${f.A}/logs/query`, body(3))).status).toBe(202);
  });
});

describe("metrics", () => {
  it("serves a cached answer to any permitted user for 15 seconds, per target and range", async () => {
    const f = await fixture();
    const post = raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "24h" });
    const r = await latestRequest(f.dev.id, "metrics");
    expect(openInput(r.sealedInput).range).toBe("24h");
    await agentAnswers(r.id, METRICS);
    const first = await post;
    expect(first.status).toBe(200);
    expect((first.json as unknown as ObsMetricsResult).series[0]?.points).toEqual([0.1, null, 0.3]);

    // the viewer gets it from memory: no request row
    const viewer = await raw(f.viewer, "POST", `${f.A}/metrics/query`, { range: "24h" });
    expect(viewer.status).toBe(200);
    expect(viewer.json).toEqual(first.json);
    expect(
      await db().select().from(obsRequests).where(eq(obsRequests.userId, f.viewer.id)),
    ).toHaveLength(0);

    // another range, and another target, are not served from it
    obsTuning.waitMs = 0;
    expect((await raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "1h" })).status).toBe(202);
    expect((await raw(f.dev, "POST", `${f.D}/metrics/query`, { range: "24h" })).status).toBe(202);
    // a user who may not see the project gets nothing from the cache
    expect((await raw(f.outsider, "POST", `${f.A}/metrics/query`, { range: "24h" })).status).toBe(
      404,
    );
  });

  it("does not cache an unavailable answer", async () => {
    const f = await fixture();
    const post = raw(f.dev, "POST", `${f.A}/metrics/query`, { range: "1h" });
    const r = await latestRequest(f.dev.id, "metrics");
    await agentAnswers(r.id, { start: 1, step: 30, series: [], unavailable: true });
    expect((await post).status).toBe(200);
    obsTuning.waitMs = 0;
    expect((await raw(f.viewer, "POST", `${f.A}/metrics/query`, { range: "1h" })).status).toBe(202);
  });
});

describe("tail audit", () => {
  it("writes at most one logs.tail row per user and target in 10 minutes", async () => {
    const f = await fixture();
    const tails = async (base: string) => {
      const t = await raw(f.dev, "POST", `${base}/logs/tail`);
      expect(t.status).toBe(201);
      await raw(f.dev, "DELETE", `${base}/logs/tail/${t.json.id}`);
    };
    await tails(f.A);
    await tails(f.A);
    await tails(f.A);
    await tails(f.D);
    await raw(f.owner, "POST", `${f.A}/logs/tail`);
    const rows = (await db().select().from(auditLog)).filter(
      (r) => r.action === "logs.tail" && r.projectId === f.p.id,
    );
    expect(rows).toHaveLength(3); // dev+app, dev+database, owner+app
    // after 10 minutes it is audited again
    await db()
      .update(auditLog)
      .set({ ts: sql`now() - interval '11 minutes'` })
      .where(and(eq(auditLog.actorId, f.dev.id), eq(auditLog.action, "logs.tail")));
    await tails(f.A);
    const again = (await db().select().from(auditLog)).filter(
      (r) => r.action === "logs.tail" && r.actorId === f.dev.id,
    );
    expect(again).toHaveLength(3);
  });
});

describe("tail limits", () => {
  it("answers 429 tail_limit for the 4th tail of one user, and frees a slot when one ends", async () => {
    const f = await fixture();
    const ids: string[] = [];
    for (let i = 0; i < 3; i++) {
      const res = await raw(f.dev, "POST", `${f.A}/logs/tail`);
      expect(res.status).toBe(201);
      ids.push(res.json.id as string);
    }
    const fourth = await raw(f.dev, "POST", `${f.A}/logs/tail`);
    expect(fourth.status).toBe(429);
    expect(fourth.json.error).toBe("tail_limit");
    expect(heldKeyCount()).toBe(3);
    expect(await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id))).toHaveLength(3);
    await raw(f.dev, "DELETE", `${f.A}/logs/tail/${ids[0]}`);
    expect((await raw(f.dev, "POST", `${f.A}/logs/tail`)).status).toBe(201);
  });

  it("limits a target to 5 tails", async () => {
    const f = await fixture();
    const users: TestUser[] = [f.dev, f.owner, f.platform];
    for (let i = 0; i < 2; i++) {
      for (const u of users) {
        if (i === 1 && u === f.platform) break; // 3 + 2 = 5
        expect((await raw(u, "POST", `${f.A}/logs/tail`)).status).toBe(201);
      }
    }
    const sixth = await raw(f.viewer, "POST", `${f.A}/logs/tail`);
    expect(sixth.status).toBe(429);
    expect(sixth.json.error).toBe("tail_limit");
  });

  it("does not take another check violation for the tail limit", async () => {
    const { isTailLimit } = await import("@server/routes/obs");
    expect(isTailLimit({ code: "23514", message: "tail limit reached" })).toBe(true);
    expect(isTailLimit({ cause: { code: "23514", message: "tail limit reached" } })).toBe(true);
    expect(
      isTailLimit({
        code: "23514",
        message: 'new row violates check constraint "obs_requests_error_code_check"',
        constraint_name: "obs_requests_error_code_check",
      }),
    ).toBe(false);
    expect(isTailLimit({ code: "23505", message: "tail limit reached" })).toBe(false);
    expect(isTailLimit(new Error("tail limit reached"))).toBe(false);
  });
});

describe("live tail stream", () => {
  it("delivers sealed batches, resumes from Last-Event-ID and ends on the ended batch", async () => {
    const f = await fixture();
    const { id, key } = await startTail(f.dev, f.A);
    const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
    expect(s.res.status).toBe(200);
    expect(s.res.headers.get("content-type")).toContain("text/event-stream");

    await agentBatch(
      id,
      { seq: 0, lines: [{ ts: "t", stream: "stdout", text: `a ${SEARCH}` }] },
      key,
    );
    await agentBatch(id, { seq: 1, lines: [{ ts: "t", stream: "stderr", text: "b" }] }, key);
    const e0 = await s.next();
    expect(e0?.event).toBe("batch");
    expect(e0?.id).toBe("0");
    expect((JSON.parse(e0?.data ?? "") as ObsTailBatch).lines?.[0]?.text).toContain(SEARCH);
    const e1 = await s.next();
    expect(e1?.id).toBe("1");
    await s.close();

    // a reconnect with Last-Event-ID: 0 gets only batch 1 (and later ones)
    await agentBatch(
      id,
      { seq: 2, marks: [{ ts: "t", kind: "deploy", text: "x" }], ended: "cancelled" },
      key,
    );
    const s2 = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`, "0");
    expect((await s2.next())?.id).toBe("1");
    expect((await s2.next())?.id).toBe("2");
    const end = await s2.next();
    expect(end?.event).toBe("end");
    expect(JSON.parse(end?.data ?? "").reason).toBe("cancelled");
    await s2.close();
  });

  it("keeps last_seen_at fresh while attached", async () => {
    const f = await fixture();
    obsTuning.bumpMs = 50;
    obsTuning.keepaliveMs = 50;
    const { id } = await startTail(f.dev, f.A);
    await db()
      .update(obsRequests)
      .set({ lastSeenAt: new Date(Date.now() - 60_000) })
      .where(eq(obsRequests.id, id));
    const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
    await s.next(300);
    const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
    expect(Date.now() - (r?.lastSeenAt?.getTime() ?? 0)).toBeLessThan(5000);
    await s.close();
  });

  it("sends gone when the key is missing (a panel restart)", async () => {
    const f = await fixture();
    const { id, key } = await startTail(f.dev, f.A);
    await agentBatch(id, { seq: 0, lines: [] }, key);
    forgetAllResultKeys();
    const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
    const e = await s.next();
    expect(e?.event).toBe("gone");
    await s.close();
  });

  it("sends nothing of someone else's tail, another target's, or a viewer's database", async () => {
    const f = await fixture();
    const { id } = await startTail(f.dev, f.A);
    expect((await raw(f.owner, "GET", `${f.A}/logs/tail/${id}/stream`)).status).toBe(404);
    expect((await raw(f.outsider, "GET", `${f.A}/logs/tail/${id}/stream`)).status).toBe(404);
    expect((await raw(f.dev, "GET", `${f.D}/logs/tail/${id}/stream`)).status).toBe(404);
    expect((await raw(f.owner, "DELETE", `${f.A}/logs/tail/${id}`)).status).toBe(404);
  });

  it("ends the tail when the role is lost, the user is blocked or the session is gone", async () => {
    obsTuning.recheckMs = 50;
    obsTuning.keepaliveMs = 50;
    obsTuning.bumpMs = 50;
    const cases = ["role", "blocked", "session"] as const;
    for (const how of cases) {
      const f = await fixture();
      const { id } = await startTail(f.dev, f.A);
      const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
      await new Promise((r) => setTimeout(r, 120));
      if (how === "role") {
        await db().delete(memberships).where(eq(memberships.userId, f.dev.id));
      } else if (how === "blocked") {
        await db()
          .insert(accessRules)
          .values({ kind: "block", matchType: "github_login", value: f.dev.login.toLowerCase() });
      } else {
        await db().delete(sessions).where(eq(sessions.userId, f.dev.id));
      }
      let end: Ev | null = null;
      for (let i = 0; i < 20 && !end; i++) {
        const e = await s.next(300);
        if (e?.event === "end") end = e;
        if (e === null && i > 15) break;
      }
      expect(end, how).not.toBeNull();
      expect(JSON.parse(end?.data ?? "{}").reason).toBe(
        how === "role" ? "forbidden" : how === "blocked" ? "blocked" : "signed_out",
      );
      // the tail itself is asked to stop and its key is gone
      const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
      expect(r?.cancelRequested, how).toBe(true);
      expect(heldKeyCount()).toBe(0);
      await s.close();
    }
  });

  it("ends the tail after a real sign-out everywhere, an admin sign-out, or the 30-day cap", async () => {
    // The shipped re-check interval is within 30 s; the test shortens it only to stay quick.
    expect(ORIG.recheckMs).toBeLessThanOrEqual(30_000);
    obsTuning.recheckMs = 50;
    obsTuning.keepaliveMs = 50;
    obsTuning.bumpMs = 50;
    for (const how of ["revoke-all", "admin", "cap"] as const) {
      const f = await fixture();
      const { id } = await startTail(f.dev, f.A);
      const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
      await new Promise((r) => setTimeout(r, 120));
      if (how === "revoke-all") {
        expect((await raw(f.dev, "POST", "/api/me/sessions/revoke-all")).status).toBe(200);
      } else if (how === "admin") {
        const res = await raw(f.platform, "POST", `/api/admin/users/${f.dev.id}/sessions/revoke`);
        expect(res.status).toBe(200);
      } else {
        await db()
          .update(sessions)
          .set({ createdAt: new Date(Date.now() - 31 * 24 * 3600 * 1000) })
          .where(eq(sessions.userId, f.dev.id));
      }
      let end: Ev | null = null;
      for (let i = 0; i < 20 && !end; i++) {
        const e = await s.next(300);
        if (e?.event === "end") end = e;
      }
      expect(end, how).not.toBeNull();
      expect(JSON.parse(end?.data ?? "{}").reason).toBe("signed_out");
      // the over-cap row is deleted by the re-check; the others were deleted by the route
      const left = await db().select().from(sessions).where(eq(sessions.userId, f.dev.id));
      expect(left, how).toHaveLength(0);
      await s.close();
    }
  });

  it("ends the tail promptly when the browser disconnects", async () => {
    const f = await fixture();
    obsTuning.detachGraceMs = 100;
    const { id } = await startTail(f.dev, f.A);
    const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
    await s.next(200);
    await s.close();
    let r: typeof obsRequests.$inferSelect | undefined;
    for (let i = 0; i < 40; i++) {
      [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
      if (r?.cancelRequested) break;
      await new Promise((res) => setTimeout(res, 50));
    }
    expect(r?.cancelRequested).toBe(true);
    expect(heldKeyCount()).toBe(0);
  });

  it("does not end the tail when the browser reconnects within the grace", async () => {
    const f = await fixture();
    obsTuning.detachGraceMs = 400;
    const { id } = await startTail(f.dev, f.A);
    const a = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
    await a.next(150);
    await a.close();
    const b = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
    await b.next(150);
    await new Promise((r) => setTimeout(r, 700));
    const [r] = await db().select().from(obsRequests).where(eq(obsRequests.id, id));
    expect(r?.cancelRequested).toBe(false);
    await b.close();
  });

  it("caps streams per user", async () => {
    const f = await fixture();
    const open: Awaited<ReturnType<typeof openStream>>[] = [];
    // 3 tails, 2 streams each is 6; the 7th is refused
    const ids: string[] = [];
    for (let i = 0; i < 3; i++) ids.push((await startTail(f.dev, f.A)).id);
    for (const id of ids) {
      for (let k = 0; k < 2; k++) {
        const s = await openStream(f.dev, `${f.A}/logs/tail/${id}/stream`);
        expect(s.res.status).toBe(200);
        open.push(s);
      }
    }
    const seventh = await raw(f.dev, "GET", `${f.A}/logs/tail/${ids[0]}/stream`);
    expect(seventh.status).toBe(429);
    expect(seventh.json.error).toBe("too_many_streams");
    for (const s of open) await s.close();
  });
});

describe("crashes", () => {
  async function seed(f: Fixture) {
    const t = new Date("2026-12-07T10:00:00Z");
    await db()
      .insert(appRuntimeEvents)
      .values([
        {
          projectId: f.p.id,
          appId: f.appId,
          containerName: "c1",
          kind: "exit",
          exitCode: 1,
          restartCount: 1,
          uptimeSeconds: 30,
          occurredAt: t,
          lastLines: "app line one",
        },
        {
          projectId: f.p.id,
          appId: f.appId,
          containerName: "c1",
          kind: "oom",
          exitCode: 137,
          oomKilled: true,
          occurredAt: new Date(t.getTime() + 1000),
          lastLines: null,
        },
        {
          projectId: f.p.id,
          databaseId: f.dbId,
          containerName: "db1",
          kind: "oom",
          exitCode: 137,
          oomKilled: true,
          occurredAt: t,
          lastLines: "db line with data",
        },
      ]);
  }

  it("gives a viewer an app's crash lines but a database's crash facts only", async () => {
    const f = await fixture();
    await seed(f);
    const app = await raw(f.viewer, "GET", `${f.A}/crashes`);
    expect(app.status).toBe(200);
    const list = app.json.crashes as { kind: string; lastLines?: string | null }[];
    expect(list.map((c) => c.kind)).toEqual(["oom", "exit"]); // newest first
    expect(list.find((c) => c.kind === "exit")?.lastLines).toBe("app line one");
    expect(app.json.linesVisible).toBe(true);

    const database = await raw(f.viewer, "GET", `${f.D}/crashes`);
    expect(database.status).toBe(200);
    const dbList = database.json.crashes as Record<string, unknown>[];
    expect(dbList).toHaveLength(1);
    expect(dbList[0]?.kind).toBe("oom");
    expect(dbList[0]?.exitCode).toBe(137);
    expect("lastLines" in (dbList[0] ?? {})).toBe(false);
    expect(database.text).not.toContain("db line with data");
    expect(database.json.linesVisible).toBe(false);

    const dev = await raw(f.dev, "GET", `${f.D}/crashes`);
    expect((dev.json.crashes as { lastLines: string }[])[0]?.lastLines).toBe("db line with data");
    expect((await raw(f.platform, "GET", `${f.D}/crashes`)).json.linesVisible).toBe(true);
  });

  it("pages by cursor, and never shows another target's or project's crashes", async () => {
    const f = await fixture();
    await seed(f);
    await db()
      .insert(appRuntimeEvents)
      .values({
        projectId: f.other.id === f.p.id ? f.p.id : f.other.id,
        appId: f.otherAppId,
        containerName: "x",
        kind: "exit",
        occurredAt: new Date(),
        lastLines: "OTHER",
      });
    const all = await raw(f.dev, "GET", `${f.A}/crashes`);
    expect(all.text).not.toContain("OTHER");
    const ids = (all.json.crashes as { id: number }[]).map((c) => c.id);
    expect(ids).toHaveLength(2);
    const older = await raw(f.dev, "GET", `${f.A}/crashes?cursor=${ids[0]}`);
    expect((older.json.crashes as { id: number }[]).map((c) => c.id)).toEqual([ids[1]]);
    expect((await raw(f.dev, "GET", `${f.A}/crashes?cursor=abc`)).status).toBe(400);
    expect((await raw(f.outsider, "GET", `${f.A}/crashes`)).status).toBe(404);
  });
});
