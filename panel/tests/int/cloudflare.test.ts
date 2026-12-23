import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  cfAccounts,
  db,
  domains,
  githubInstallations,
  githubRepos,
  jobs,
} from "@server/db";
import { eq, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request, tag } from "./helpers";

const rid = () => randomInt(1_000_000, 2_000_000_000);
const TOKEN = "cf-secret-token-0123456789-ABCDEFGHIJ";
const hex32 = () => tag().repeat(4);

let kp: { publicKey: Uint8Array; privateKey: Uint8Array };

// Test files share one database and one platform key row, and another file
// replaces that row, so this file seals with a key of its own: the real
// seal() code path is replaced by libsodium's seal with a local keypair.
vi.mock("@server/seal", async () => {
  const sodium = (await import("libsodium-wrappers")).default;
  await sodium.ready;
  const pair = sodium.crypto_box_keypair();
  (globalThis as { __cfTestKey?: typeof pair }).__cfTestKey = pair;
  return {
    seal: async (plain: string) => ({
      sealed: sodium.crypto_box_seal(plain, pair.publicKey),
      keyId: "testkey1",
    }),
  };
});

beforeAll(async () => {
  await sodium.ready;
  kp = (globalThis as { __cfTestKey?: typeof kp }).__cfTestKey as typeof kp;
  process.env.CF_CONFIGURED = "true";
});
afterAll(() => {
  delete process.env.CF_CONFIGURED;
});

async function makeApp(projectId: string) {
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
  const slug = `app-${tag()}`;
  await db()
    .insert(apps)
    .values({ projectId, slug, name: slug, repoId, productionBranch: "main", rootDir: "." });
  return slug;
}

async function setup() {
  const owner = await makeUser();
  const admin = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const project = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  return {
    owner,
    admin,
    dev,
    viewer,
    outsider,
    project,
    url: `/api/projects/${project.slug}/cloudflare-accounts`,
  };
}

const connectBody = (over: Record<string, unknown> = {}) => ({
  name: `acct-${tag()}`,
  accountId: hex32(),
  token: TOKEN,
  ...over,
});

const jobsFor = (id: string) =>
  db().select().from(jobs).where(sql`${jobs.payload}->>'cf_account_id' = ${id}`);

describe("cloudflare accounts API: permissions", () => {
  it("only admins and above can list or change; everyone else is refused", async () => {
    const s = await setup();
    for (const u of [s.viewer, s.dev]) {
      expect((await request(u, "GET", s.url)).status).toBe(403);
      expect((await request(u, "POST", s.url, connectBody())).status).toBe(403);
    }
    // Outsiders: 404 before any validation message, even for a bad body.
    expect((await request(s.outsider, "GET", s.url)).status).toBe(404);
    expect((await request(s.outsider, "POST", s.url, { bad: true })).status).toBe(404);
    expect((await request(null, "GET", s.url)).status).toBe(401);

    const made = await request(s.admin, "POST", s.url, connectBody());
    expect(made.status).toBe(201);
    const id = made.json.id as string;
    for (const u of [s.viewer, s.dev]) {
      expect((await request(u, "PATCH", `${s.url}/${id}`, { token: TOKEN })).status).toBe(403);
      expect((await request(u, "DELETE", `${s.url}/${id}`, { confirm: "x" })).status).toBe(403);
    }
    expect((await request(s.outsider, "PATCH", `${s.url}/${id}`, { token: TOKEN })).status).toBe(
      404,
    );
    expect((await request(s.owner, "GET", s.url)).status).toBe(200);
  });
});

describe("cloudflare accounts API: connect", () => {
  it("seals the token, inserts the row and the cf_connect job together", async () => {
    const s = await setup();
    const body = connectBody();
    const r = await request(s.admin, "POST", s.url, body);
    expect(r.status).toBe(201);
    const id = r.json.id as string;
    expect(JSON.stringify(r.json)).not.toContain(TOKEN);

    const [row] = await db().select().from(cfAccounts).where(eq(cfAccounts.id, id));
    expect(row?.status).toBe("connecting");
    expect(row?.projectId).toBe(s.project.id);
    // The bytes at rest are a sealed box: not the token, and the agent's key opens them.
    const sealed = new Uint8Array(row?.sealedApiToken as Buffer);
    expect(Buffer.from(sealed).includes(Buffer.from(TOKEN))).toBe(false);
    expect(row?.keyId).toBe("testkey1");
    const opened = sodium.crypto_box_seal_open(sealed, kp.publicKey, kp.privateKey);
    expect(sodium.to_string(opened)).toBe(TOKEN);

    const js = await jobsFor(id);
    expect(js).toHaveLength(1);
    expect(js[0]).toMatchObject({
      type: "cf_connect",
      projectId: s.project.id,
      requestedBy: s.admin.id,
      status: "queued",
      payload: { cf_account_id: id },
    });
    // The job payload and the audit row carry no token.
    expect(JSON.stringify(js[0]?.payload)).not.toContain(TOKEN);
    const logs = await db().select().from(auditLog).where(eq(auditLog.target, body.name));
    expect(logs.map((l) => l.action)).toEqual(["cf.connect_requested"]);
    expect(JSON.stringify(logs)).not.toContain(TOKEN);
  });

  it("rejects bad input without echoing it, and an already connected account with 409", async () => {
    const s = await setup();
    const bad = await request(
      s.admin,
      "POST",
      s.url,
      connectBody({ accountId: "nope", token: "short" }),
    );
    expect(bad.status).toBe(400);
    expect(bad.json.error).toBe("invalid_input");
    expect(JSON.stringify(bad.json)).not.toContain("short");
    const spaced = await request(
      s.admin,
      "POST",
      s.url,
      connectBody({ token: `${TOKEN}\n${TOKEN}` }),
    );
    expect(spaced.status).toBe(400);
    expect(JSON.stringify(spaced.json)).not.toContain(TOKEN);
    const big = await request(s.admin, "POST", s.url, connectBody({ token: "x".repeat(20_000) }));
    expect(big.status).toBe(413);

    const id = hex32();
    expect((await request(s.admin, "POST", s.url, connectBody({ accountId: id }))).status).toBe(
      201,
    );
    // The same Cloudflare account from another project is refused, without saying where it is.
    const other = await makeUser();
    const p2 = await makeProject([[other, "admin"]]);
    const dup = await request(
      other,
      "POST",
      `/api/projects/${p2.slug}/cloudflare-accounts`,
      connectBody({ accountId: id }),
    );
    expect(dup.status).toBe(409);
    expect(dup.json).toEqual({ error: "account_in_use" });
  });
});

describe("cloudflare accounts API: list, replace, disconnect", () => {
  it("never returns a token or sealed value, and lists what a disconnect removes", async () => {
    const s = await setup();
    const made = await request(s.admin, "POST", s.url, connectBody());
    const id = made.json.id as string;
    const app = await makeApp(s.project.id);
    await db()
      .update(cfAccounts)
      .set({
        status: "connected",
        zones: [{ id: "z1", name: "example.com" }],
        tunnelName: "modulo-x",
      })
      .where(eq(cfAccounts.id, id));
    const [a] = await db().select({ id: apps.id }).from(apps).where(eq(apps.slug, app));
    await db()
      .insert(domains)
      .values({
        appId: a?.id as string,
        projectId: s.project.id,
        hostname: `*.l-${tag()}.example.com`,
        mode: "account",
        cfAccountId: id,
        status: "pending",
        deadlineAt: new Date(Date.now() + 86_400_000),
      });

    const list = await request(s.admin, "GET", s.url);
    expect(list.status).toBe(200);
    const text = JSON.stringify(list.json);
    expect(text).not.toContain(TOKEN);
    const acct = (list.json.accounts as Array<Record<string, unknown>>)[0] ?? {};
    expect(Object.keys(acct).sort()).toEqual(
      [
        "accountIdLast4",
        "createdAt",
        "domains",
        "error",
        "id",
        "name",
        "status",
        "tunnelName",
        "updatedAt",
        "zones",
      ].sort(),
    );
    expect(acct.zones).toEqual(["example.com"]);
    expect(acct.domains).toEqual([{ hostname: expect.stringMatching(/^\*\.l-/), app }]);
    expect((acct.accountIdLast4 as string).length).toBe(4);
  });

  it("replaces the token (sealed anew) and queues a reconnect", async () => {
    const s = await setup();
    const id = (await request(s.admin, "POST", s.url, connectBody())).json.id as string;
    await db()
      .update(cfAccounts)
      .set({ status: "error", error: "bad" })
      .where(eq(cfAccounts.id, id));
    const next = "second-token-ZZZZZZZZZZZZZZZZZZZZZZ";
    const r = await request(s.admin, "PATCH", `${s.url}/${id}`, { token: next });
    expect(r.status).toBe(202);
    const [row] = await db().select().from(cfAccounts).where(eq(cfAccounts.id, id));
    expect(row?.status).toBe("connecting");
    expect(row?.error).toBeNull();
    expect(
      sodium.to_string(
        sodium.crypto_box_seal_open(
          new Uint8Array(row?.sealedApiToken as Buffer),
          kp.publicKey,
          kp.privateKey,
        ),
      ),
    ).toBe(next);
    expect((await jobsFor(id)).filter((j) => j.type === "cf_connect")).toHaveLength(2);
    // An account of another project is a 404.
    const other = await makeUser();
    const p2 = await makeProject([[other, "admin"]]);
    expect(
      (
        await request(other, "PATCH", `/api/projects/${p2.slug}/cloudflare-accounts/${id}`, {
          token: next,
        })
      ).status,
    ).toBe(404);
  });

  it("disconnect needs the typed name, then queues cf_disconnect once", async () => {
    const s = await setup();
    const body = connectBody();
    const id = (await request(s.admin, "POST", s.url, body)).json.id as string;
    const wrong = await request(s.admin, "DELETE", `${s.url}/${id}`, { confirm: "nope" });
    expect(wrong.status).toBe(400);
    expect(wrong.json.error).toBe("confirmation_mismatch");
    expect((await jobsFor(id)).filter((j) => j.type === "cf_disconnect")).toHaveLength(0);

    expect(
      (await request(s.admin, "DELETE", `${s.url}/${id}`, { confirm: body.name })).status,
    ).toBe(202);
    expect(
      (await request(s.admin, "DELETE", `${s.url}/${id}`, { confirm: body.name })).status,
    ).toBe(202);
    const [row] = await db().select().from(cfAccounts).where(eq(cfAccounts.id, id));
    expect(row?.status).toBe("disconnecting");
    expect((await jobsFor(id)).filter((j) => j.type === "cf_disconnect")).toHaveLength(1);
    // The panel only queues: the row stays until the agent has cleaned up.
    expect((await request(s.admin, "PATCH", `${s.url}/${id}`, { token: TOKEN })).status).toBe(409);
  });
});

describe("domains API, mode account", () => {
  async function connected(s: Awaited<ReturnType<typeof setup>>, zones = ["example.com"]) {
    const id = (await request(s.admin, "POST", s.url, connectBody())).json.id as string;
    await db()
      .update(cfAccounts)
      .set({ status: "connected", zones: zones.map((name) => ({ id: `z-${name}`, name })) })
      .where(eq(cfAccounts.id, id));
    return id;
  }

  it("adds a wildcard on a connected account without the platform token", async () => {
    const s = await setup();
    const acct = await connected(s);
    const app = await makeApp(s.project.id);
    delete process.env.CF_CONFIGURED;
    try {
      const url = `/api/projects/${s.project.slug}/apps/${app}/domains`;
      const r = await request(s.admin, "POST", url, {
        hostname: `*.W-${tag()}.Example.com`,
        mode: "account",
        cfAccountId: acct,
      });
      expect(r.status).toBe(201);
      const [row] = await db()
        .select()
        .from(domains)
        .where(eq(domains.id, r.json.id as string));
      expect(row).toMatchObject({
        mode: "account",
        cfAccountId: acct,
        status: "pending",
      });
      expect(row?.hostname).toMatch(/^\*\.w-[0-9a-f]{8}\.example\.com$/);
      const js = await db()
        .select()
        .from(jobs)
        .where(sql`${jobs.payload}->>'domain_id' = ${row?.id as string}`);
      expect(js.map((j) => j.type)).toEqual(["domain_add"]);
      const list = await request(s.viewer, "GET", url);
      expect(list.status).toBe(200);
      expect((list.json.accounts as unknown[]).length).toBe(1);
      expect(JSON.stringify(list.json)).not.toContain("sealed");
    } finally {
      process.env.CF_CONFIGURED = "true";
    }
  });

  it("refuses: no zone, foreign account, unconnected account, missing account, base domain", async () => {
    const s = await setup();
    const acct = await connected(s);
    const app = await makeApp(s.project.id);
    const url = `/api/projects/${s.project.slug}/apps/${app}/domains`;
    const post = (body: unknown) => request(s.admin, "POST", url, body);

    const noZone = await post({ hostname: "www.other.org", mode: "account", cfAccountId: acct });
    expect(noZone.status).toBe(400);
    expect(noZone.json.error).toBe("no_zone");
    expect((await post({ hostname: "www.example.com", mode: "account" })).json.error).toBe(
      "account_required",
    );
    expect(
      (await post({ hostname: "x.platform.test", mode: "account", cfAccountId: acct })).status,
    ).toBe(400);
    expect(
      (await post({ hostname: "x.example.com", mode: "saas", cfAccountId: acct })).status,
    ).toBe(400);

    // Another project's account is a plain 404.
    const other = await makeUser();
    const p2 = await makeProject([[other, "admin"]]);
    const foreignUrl = `/api/projects/${p2.slug}/cloudflare-accounts`;
    const fid = (await request(other, "POST", foreignUrl, connectBody())).json.id as string;
    await db()
      .update(cfAccounts)
      .set({ status: "connected", zones: [{ id: "z", name: "example.com" }] })
      .where(eq(cfAccounts.id, fid));
    expect(
      (await post({ hostname: "www.example.com", mode: "account", cfAccountId: fid })).status,
    ).toBe(404);

    // Not connected.
    await db().update(cfAccounts).set({ status: "error" }).where(eq(cfAccounts.id, acct));
    const nc = await post({ hostname: "www.example.com", mode: "account", cfAccountId: acct });
    expect(nc.status).toBe(409);
    expect(nc.json.error).toBe("account_not_connected");
    expect(
      await db().select().from(domains).where(eq(domains.projectId, s.project.id)),
    ).toHaveLength(0);
  });

  it("the name is still unique across the platform in Mode 2", async () => {
    const s = await setup();
    const acct = await connected(s);
    const a1 = await makeApp(s.project.id);
    const a2 = await makeApp(s.project.id);
    const b = { hostname: `u-${tag()}.example.com`, mode: "account", cfAccountId: acct };
    expect(
      (await request(s.admin, "POST", `/api/projects/${s.project.slug}/apps/${a1}/domains`, b))
        .status,
    ).toBe(201);
    const dup = await request(
      s.admin,
      "POST",
      `/api/projects/${s.project.slug}/apps/${a2}/domains`,
      b,
    );
    expect(dup.status).toBe(409);
    expect(dup.json).toEqual({ error: "name_in_use" });
  });
});
