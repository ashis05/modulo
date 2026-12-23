import { randomInt } from "node:crypto";
import { api } from "@server/app";
import {
  apps,
  auditLog,
  databaseLinks,
  databases,
  db,
  dbRequests,
  dbResults,
  githubInstallations,
  githubRepos,
  jobs,
} from "@server/db";
import { browserTuning } from "@server/routes/db-browser";
import { forgetAllResultKeys } from "@server/routes/dbresult";
import { eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import type { DbRequestInput, DbResultBody } from "../../src/shared/contracts";
import { makeProject, makeUser, type TestUser, tag } from "./helpers";

// GET /projects/:slug/apps/:app/migrations/applied. A stand-in for the agent
// opens the sealed input and seals an answer to the request's own result key.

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
beforeEach(() => {
  h.pub = kp.publicKey;
  forgetAllResultKeys();
  browserTuning.waitMs = 20_000;
});
const made: string[] = [];
afterEach(async () => {
  if (made.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, made.splice(0)));
  browserTuning.waitMs = 20_000;
});

const rid = () => randomInt(1_000_000, 2_000_000_000);

async function get(user: Pick<TestUser, "cookie"> | null, path: string) {
  const headers: Record<string, string> = { origin: process.env.BETTER_AUTH_URL ?? "" };
  if (user?.cookie) headers.cookie = user.cookie;
  const res = await api.request(path, { method: "GET", headers });
  const text = await res.text();
  let json: Record<string, unknown> = {};
  try {
    json = text ? JSON.parse(text) : {};
  } catch {
    // not JSON
  }
  return { status: res.status, json, text, headers: res.headers };
}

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

async function addApp(projectId: string, slug: string) {
  const inst = rid();
  await db()
    .insert(githubInstallations)
    .values({ installationId: inst, accountLogin: `acct-${inst}`, accountType: "User" });
  const repoId = rid();
  await db()
    .insert(githubRepos)
    .values({
      repoId,
      installationId: inst,
      fullName: `acct/r-${repoId}`,
      private: true,
      defaultBranch: "main",
    });
  const [row] = await db()
    .insert(apps)
    .values({ projectId, slug, name: slug, repoId, productionBranch: "main", rootDir: "." })
    .returning({ id: apps.id });
  if (!row) throw new Error("app insert failed");
  return row.id;
}

async function link(projectId: string, appId: string, databaseId: string, envKey: string) {
  await db().insert(databaseLinks).values({ projectId, appId, databaseId, envKey });
}

async function fixture() {
  const owner = await makeUser();
  const dev = await makeUser();
  const dev2 = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const p = await makeProject([
    [owner, "owner"],
    [dev, "developer"],
    [dev2, "developer"],
    [viewer, "viewer"],
  ]);
  const other = await makeProject([[outsider, "owner"]]);
  const dbId = await addDb(p.id, "main");
  const appSlug = `web-${tag()}`;
  const appId = await addApp(p.id, appSlug);
  await link(p.id, appId, dbId, "DATABASE_URL");
  const otherApp = `theirs-${tag()}`;
  await addApp(other.id, otherApp);
  const path = `/api/projects/${p.slug}/apps/${appSlug}/migrations/applied`;
  return { owner, dev, dev2, viewer, outsider, p, other, dbId, appId, appSlug, otherApp, path };
}

const APPLIED = {
  recognized: true,
  tools: ["rails"],
  unreadable: [],
  truncated: false,
  migrations: [{ tool: "rails", name: "20240502000000", applied_at: null, batch: null }],
};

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

// What the agent does: open the input, seal the answer to the request's key, notify.
async function agentAnswers(requestId: string, answer: DbResultBody): Promise<DbRequestInput> {
  const [r] = await db().select().from(dbRequests).where(eq(dbRequests.id, requestId));
  if (!r?.sealedInput) throw new Error("no sealed input");
  const input = JSON.parse(
    sodium.to_string(sodium.crypto_box_seal_open(r.sealedInput, kp.publicKey, kp.privateKey)),
  ) as DbRequestInput;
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
  await db().execute(sql`select pg_notify('db_results', ${requestId})`);
  return input;
}

describe("who may read", () => {
  it("allows developer, owner; refuses the viewer (403), outsiders (404) and anonymous (401)", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    for (const u of [f.dev, f.owner]) expect((await get(u, f.path)).status).toBe(202);
    const viewer = await get(f.viewer, f.path);
    expect(viewer.status).toBe(403);
    expect(viewer.json.needs).toBe("developer");
    expect((await get(f.outsider, f.path)).status).toBe(404);
    expect((await get(null, f.path)).status).toBe(401);
    // Refused callers left nothing behind.
    const rows = await db().select().from(dbRequests).where(eq(dbRequests.userId, f.viewer.id));
    expect(rows).toHaveLength(0);
  });

  it("checks can() before validating the input", async () => {
    const f = await fixture();
    expect((await get(f.viewer, `${f.path}?database=BAD NAME`)).status).toBe(403);
    expect((await get(f.outsider, `${f.path}?database=BAD NAME`)).status).toBe(404);
    expect((await get(f.dev, `${f.path}?database=BAD NAME`)).status).toBe(400);
  });

  it("refuses an app of another project, whoever asks", async () => {
    const f = await fixture();
    const cross = `/api/projects/${f.p.slug}/apps/${f.otherApp}/migrations/applied`;
    expect((await get(f.dev, cross)).status).toBe(404);
    expect((await get(f.owner, cross)).status).toBe(404);
    const theirs = `/api/projects/${f.other.slug}/apps/${f.appSlug}/migrations/applied`;
    expect((await get(f.outsider, theirs)).status).toBe(404);
    expect((await get(f.dev, theirs)).status).toBe(404); // not a member of that project
    expect(await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id))).toHaveLength(0);
  });
});

describe("the flow", () => {
  it("answers the GET in one go, once, to the requester only", async () => {
    const f = await fixture();
    const call = get(f.dev, f.path);
    const r = await latestRequest(f.dev.id);
    expect(r.op).toBe("migrations.read");
    expect(r.mode).toBe("read");
    expect(r.status).toBe("queued");
    expect(r.databaseId).toBe(f.dbId);
    const [job] = await db().select().from(jobs).where(eq(jobs.requestedBy, f.dev.id));
    expect(job?.type).toBe("migrations_read");
    expect(job?.payload).toEqual({ request_id: r.id });
    expect(job?.projectId).toBe(f.p.id);

    const seen = await agentAnswers(r.id, { ms: 3, migrations: APPLIED });
    expect(seen.op).toBe("migrations.read");
    expect(seen.app).toBe(f.appId);
    expect(seen.sql).toBeUndefined();
    expect(seen.result_key.length).toBeGreaterThan(40);

    const res = await call;
    expect(res.status).toBe(200);
    expect(res.json).toEqual({ database: "main", applied: APPLIED });
    expect(res.headers.get("cache-control")).toBe("no-store");

    // Delivered once.
    const again = await get(f.dev, `${f.path}/requests/${r.id}`);
    expect(again.status).toBe(404);
    expect(await db().select().from(dbResults).where(eq(dbResults.requestId, r.id))).toHaveLength(
      0,
    );

    // Audited as migrations.read, with ids only.
    const rows = await db().select().from(auditLog).where(eq(auditLog.projectId, f.p.id));
    const a = rows.find((x) => x.action === "migrations.read");
    expect(a?.actorId).toBe(f.dev.id);
    expect(a?.target).toBe(f.appSlug);
    expect(JSON.stringify(a?.metadata)).not.toContain("20240502000000");
  });

  it("answers 202 with an id, then the poll delivers to the requester only", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const first = await get(f.dev, f.path);
    expect(first.status).toBe(202);
    const id = first.json.id as string;
    const poll = `${f.path}/requests/${id}`;
    expect((await get(f.dev, poll)).status).toBe(202);
    await agentAnswers(id, { ms: 1, migrations: APPLIED });
    // Another developer of the project cannot take it; neither can a viewer or outsider.
    expect((await get(f.dev2, poll)).status).toBe(404);
    expect((await get(f.viewer, poll)).status).toBe(403);
    expect((await get(f.outsider, poll)).status).toBe(404);
    const ok = await get(f.dev, poll);
    expect(ok.status).toBe(200);
    expect(ok.json).toEqual({ database: "main", applied: APPLIED });
    expect((await get(f.dev, poll)).status).toBe(404);
  });

  it("does not hand an answer that is not a migrations answer", async () => {
    const f = await fixture();
    browserTuning.waitMs = 0;
    const id = (await get(f.dev, f.path)).json.id as string;
    await agentAnswers(id, { ms: 1, error: { sqlstate: "42501", message: "secret-detail" } });
    const res = await get(f.dev, `${f.path}/requests/${id}`);
    expect(res.status).toBe(422);
    expect(res.json).toEqual({ error: "unreadable" });
    expect(res.text).not.toContain("secret-detail");
  });
});

describe("which database", () => {
  it("is 409 no_database when the app has no linked Postgres", async () => {
    const f = await fixture();
    const slug = `bare-${tag()}`;
    await addApp(f.p.id, slug);
    const redis = await addDb(f.p.id, "cache", "redis");
    const appRow = (await db().select().from(apps).where(eq(apps.slug, slug)))[0];
    await link(f.p.id, appRow?.id as string, redis, "REDIS_URL");
    const res = await get(f.dev, `/api/projects/${f.p.slug}/apps/${slug}/migrations/applied`);
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("no_database");
  });

  it("asks which one when two are linked, and refuses one that is not linked", async () => {
    const f = await fixture();
    const second = await addDb(f.p.id, "reports");
    await link(f.p.id, f.appId, second, "REPORTS_URL");
    await addDb(f.p.id, "unlinked");
    const res = await get(f.dev, f.path);
    expect(res.status).toBe(409);
    expect(res.json).toEqual({ error: "database_required", databases: ["main", "reports"] });
    expect((await get(f.dev, `${f.path}?database=unlinked`)).status).toBe(404);
    expect((await get(f.dev, `${f.path}?database=nope`)).status).toBe(404);
    browserTuning.waitMs = 0;
    expect((await get(f.dev, `${f.path}?database=reports`)).status).toBe(202);
    const r = await latestRequest(f.dev.id);
    expect(r.databaseId).toBe(second);
  });
});
