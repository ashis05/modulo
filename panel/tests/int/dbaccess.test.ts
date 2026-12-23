import { api } from "@server/app";
import {
  auditLog,
  databases,
  db,
  dbAccessWindows,
  dbLogins,
  jobs,
  platformKeys,
  projects,
} from "@server/db";
import { AGENT_KEY_NAME, resetKeyCache } from "@server/seal";
import { and, eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request, type TestUser, tag } from "./helpers";

const PANEL = process.env.BETTER_AUTH_URL ?? "";
const projectIds: string[] = [];
let kp: { publicKey: Uint8Array; privateKey: Uint8Array };
let blob: string; // a sealed box, as the browser makes one
const SCRAM = `SCRAM-SHA-256$4096:${"c2FsdHNhbHRzYWx0c2FsdA=="}$${"A".repeat(43)}=:${"B".repeat(43)}=`;

async function publishKey() {
  await db()
    .insert(platformKeys)
    .values({ name: AGENT_KEY_NAME, keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) })
    .onConflictDoUpdate({
      target: platformKeys.name,
      set: { keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) },
    });
  resetKeyCache();
}

beforeAll(async () => {
  await sodium.ready;
  kp = sodium.crypto_box_keypair();
  blob = Buffer.from(sodium.crypto_box_seal(SCRAM, kp.publicKey)).toString("base64");
});
beforeEach(async () => {
  process.env.DESKTOP_ACCESS_HOST_SUFFIX = "platform.test";
  await publishKey();
});
afterEach(async () => {
  vi.restoreAllMocks();
  if (projectIds.length) {
    await db().delete(databases).where(inArray(databases.projectId, projectIds));
  }
  projectIds.length = 0;
});
afterAll(() => {
  delete process.env.DESKTOP_ACCESS_HOST_SUFFIX;
});

async function insertDb(projectId: string, o: Partial<typeof databases.$inferInsert> = {}) {
  const secret = Buffer.from("SEALED-SECRET-BYTES");
  const [row] = await db()
    .insert(databases)
    .values({
      projectId,
      slug: `db-${tag()}`,
      kind: "postgres",
      version: "18",
      memoryMb: 64,
      cpuMillis: 100,
      diskQuotaMb: 128,
      status: "ready",
      sealedPassword: secret,
      sealedRoPassword: secret,
      sealedRwPassword: secret,
      keyId: "k",
      imageRef: "registry/img@sha256:abc",
      ...o,
    })
    .returning({ id: databases.id, slug: databases.slug, label: databases.gatewayLabel });
  return row as { id: string; slug: string; label: string };
}

async function setup() {
  const owner = await makeUser();
  const admin = await makeUser();
  const dev = await makeUser();
  const dev2 = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const project = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [dev, "developer"],
    [dev2, "developer"],
    [viewer, "viewer"],
  ]);
  projectIds.push(project.id);
  const d = await insertDb(project.id);
  const base = `/api/projects/${project.slug}/databases/${d.slug}/access`;
  return { owner, admin, dev, dev2, viewer, outsider, project, d, base };
}
type S = Awaited<ReturnType<typeof setup>>;

const putLogin = (u: TestUser | null, s: S, body: unknown) =>
  request(u, "PUT", `${s.base}/login`, body);
const okLogin = (access: "read" | "write" = "read") => ({ access, sealed_verifier: blob });
const openWin = (u: TestUser | null, s: S, body: unknown = {}) =>
  request(u, "POST", `${s.base}/windows`, body);

// A login made ready the way the agent would.
async function readyLogin(s: S, u: TestUser, access: "read" | "write" = "read") {
  const r = await putLogin(u, s, okLogin(access));
  expect(r.status).toBe(200);
  const id = (r.json.login as { id: string }).id;
  await db().update(dbLogins).set({ status: "ready" }).where(eq(dbLogins.id, id));
  return id;
}

const jobsOf = (s: S, type: string) =>
  db()
    .select()
    .from(jobs)
    .where(and(eq(jobs.type, type), eq(jobs.projectId, s.project.id)));

const liveWindows = (loginId: string) =>
  db()
    .select({ id: dbAccessWindows.id, status: dbAccessWindows.status })
    .from(dbAccessWindows)
    .where(
      and(
        eq(dbAccessWindows.loginId, loginId),
        inArray(dbAccessWindows.status, ["requested", "open"]),
      ),
    );

describe("desktop access API: who may do what", () => {
  it("answers an outsider 404 and a viewer 403 on every route, before any validation", async () => {
    const s = await setup();
    const w = "0194f2d6-0000-7000-8000-000000000000";
    const routes: Array<[string, string, unknown]> = [
      ["GET", s.base, undefined],
      ["PUT", `${s.base}/login`, { garbage: true }],
      ["DELETE", `${s.base}/login?user=not-a-uuid`, undefined],
      ["POST", `${s.base}/windows`, { ttl_minutes: -5 }],
      ["GET", `${s.base}/windows/not-a-uuid`, undefined],
      ["DELETE", `${s.base}/windows/not-a-uuid`, undefined],
      ["GET", `${s.base}/windows/${w}`, undefined],
    ];
    for (const [m, path, body] of routes) {
      expect((await request(s.outsider, m, path, body)).status, `outsider ${m} ${path}`).toBe(404);
      expect((await request(s.viewer, m, path, body)).status, `viewer ${m} ${path}`).toBe(403);
      expect((await request(null, m, path, body)).status, `anon ${m} ${path}`).toBe(401);
    }
    expect(await db().select().from(dbLogins).where(eq(dbLogins.projectId, s.project.id))).toEqual(
      [],
    );
  });

  it("a developer cannot create a write login, by PUT or by upgrading", async () => {
    const s = await setup();
    const r = await putLogin(s.dev, s, okLogin("write"));
    expect(r.status).toBe(403);
    expect(r.json.needs).toBe("admin");
    expect(await db().select().from(dbLogins).where(eq(dbLogins.projectId, s.project.id))).toEqual(
      [],
    );

    const id = await readyLogin(s, s.dev, "read");
    const up = await putLogin(s.dev, s, okLogin("write"));
    expect(up.status).toBe(403);
    const [row] = await db().select().from(dbLogins).where(eq(dbLogins.id, id));
    expect(row?.access).toBe("read");

    // An admin may.
    const a = await putLogin(s.admin, s, okLogin("write"));
    expect(a.status).toBe(200);
    expect((a.json.login as { access: string }).access).toBe("write");
  });

  it("a write login of someone who is now only a developer cannot open a window", async () => {
    const s = await setup();
    const [d] = [s.d];
    const [row] = await db()
      .insert(dbLogins)
      .values({
        databaseId: d.id,
        projectId: s.project.id,
        userId: s.dev.id,
        access: "write",
        roleName: `ix_${s.dev.id.replaceAll("-", "").slice(-12)}`,
        status: "ready",
        sealedVerifier: Buffer.from(blob, "base64"),
      })
      .returning({ id: dbLogins.id });
    const r = await openWin(s.dev, s);
    expect(r.status).toBe(403);
    expect(await liveWindows(row?.id as string)).toEqual([]);
  });

  it("users cannot see or close each other's windows without access_manage; owners can", async () => {
    const s = await setup();
    await readyLogin(s, s.dev);
    const w = await openWin(s.dev, s, { ttl_minutes: 30 });
    expect(w.status).toBe(201);
    const wid = w.json.id as string;

    expect((await request(s.dev, "GET", `${s.base}/windows/${wid}`)).status).toBe(200);
    // A peer developer and an admin (no access_manage) see nothing.
    for (const peer of [s.dev2, s.admin]) {
      expect((await request(peer, "GET", `${s.base}/windows/${wid}`)).status).toBe(404);
      const del = await request(peer, "DELETE", `${s.base}/windows/${wid}`);
      expect(del.status).toBe(404);
    }
    expect(await jobsOf(s, "db_access_close")).toEqual([]);
    // The state list shows a peer only their own.
    const peerState = await request(s.dev2, "GET", s.base);
    expect(peerState.json.window).toBeNull();
    expect(peerState.json.all).toBeNull();
    const adminState = await request(s.admin, "GET", s.base);
    expect(adminState.json.all).toBeNull();

    // The owner sees it, in the list too, and closes it.
    const ownerState = await request(s.owner, "GET", s.base);
    const all = ownerState.json.all as { windows: Array<{ id: string; user: string }> };
    expect(all.windows.map((x) => x.id)).toEqual([wid]);
    expect(all.windows[0]?.user).toBe(s.dev.login);
    expect((await request(s.owner, "GET", `${s.base}/windows/${wid}`)).status).toBe(200);
    expect((await request(s.owner, "DELETE", `${s.base}/windows/${wid}`)).status).toBe(202);
    const closes = await jobsOf(s, "db_access_close");
    expect(closes).toHaveLength(1);
    expect(closes[0]?.payload).toEqual({ window_id: wid });
    expect(closes[0]?.requestedBy).toBe(s.owner.id);
    // The owner of the window can close their own.
    expect((await request(s.dev, "DELETE", `${s.base}/windows/${wid}`)).status).toBe(202);
  });

  it("removing a login: your own, or anyone's only with access_manage", async () => {
    const s = await setup();
    const id = await readyLogin(s, s.dev);
    const peer = await request(s.dev2, "DELETE", `${s.base}/login?user=${s.dev.id}`);
    expect(peer.status).toBe(403);
    expect(peer.json.needs).toBe("owner");
    const nothing = await request(s.dev2, "DELETE", `${s.base}/login`);
    expect(nothing.status).toBe(404);
    expect((await request(s.owner, "DELETE", `${s.base}/login?user=${s.dev.id}`)).status).toBe(202);
    const removes = await jobsOf(s, "db_access_remove");
    expect(removes.map((j) => j.payload)).toEqual([{ login_id: id }]);
    expect((await request(s.dev, "DELETE", `${s.base}/login`)).status).toBe(202);
    // While a removal is queued, the login cannot be set up again.
    expect((await putLogin(s.dev, s, okLogin())).status).toBe(409);
    expect((await openWin(s.dev, s)).status).toBe(409);
  });

  it("the manager list carries user ids; an owner removes someone else's login by that id; others never see ids", async () => {
    const s = await setup();
    const id = await readyLogin(s, s.dev);
    // The login's owner and every non-manager see no user_id anywhere.
    const own = await request(s.dev, "GET", s.base);
    expect(own.json.login).not.toHaveProperty("user_id");
    expect(own.json.all).toBeNull();
    for (const peer of [s.dev2, s.admin]) {
      const r = await request(peer, "GET", s.base);
      expect(r.json.all).toBeNull();
      expect(JSON.stringify(r.json)).not.toContain(s.dev.id);
    }
    // The owner's list has it, and DELETE ?user=<that id> works.
    const ownerState = await request(s.owner, "GET", s.base);
    const all = ownerState.json.all as {
      logins: Array<{ id: string; user: string; user_id?: string }>;
    };
    const row = all.logins.find((l) => l.id === id);
    expect(row?.user_id).toBe(s.dev.id);
    expect(ownerState.json.login).toBeNull();
    expect((await request(s.owner, "DELETE", `${s.base}/login?user=${row?.user_id}`)).status).toBe(
      202,
    );
    expect((await jobsOf(s, "db_access_remove")).map((j) => j.payload)).toEqual([{ login_id: id }]);
    // A developer cannot use an id (not even their own list gives one).
    expect((await request(s.dev2, "DELETE", `${s.base}/login?user=${s.dev.id}`)).status).toBe(403);
  });

  it("every id from another project is 404", async () => {
    const s = await setup();
    const other = await setup();
    await readyLogin(other, other.dev);
    const ow = await openWin(other.dev, other, {});
    expect(ow.status).toBe(201);
    // The other project's database name, under my project.
    const wrongBase = `/api/projects/${s.project.slug}/databases/${other.d.slug}/access`;
    for (const [m, p, b] of [
      ["GET", wrongBase, undefined],
      ["PUT", `${wrongBase}/login`, okLogin()],
      ["POST", `${wrongBase}/windows`, {}],
      ["DELETE", `${wrongBase}/login`, undefined],
    ] as const) {
      expect((await request(s.owner, m, p, b)).status, `${m} ${p}`).toBe(404);
    }
    // The other project's window id, under my own database (even as my owner).
    const wid = ow.json.id as string;
    expect((await request(s.owner, "GET", `${s.base}/windows/${wid}`)).status).toBe(404);
    expect((await request(s.owner, "DELETE", `${s.base}/windows/${wid}`)).status).toBe(404);
    // A platform admin who is not a member still gets 404 for a database not in that project.
    const pa = await makeUser({ admin: true });
    expect((await request(pa, "GET", wrongBase)).status).toBe(404);
    expect((await request(pa, "GET", s.base)).status).toBe(200);
  });
});

describe("desktop access API: login and windows", () => {
  it("creates a login (pending), replaces the password, and queues the job", async () => {
    const s = await setup();
    const r = await putLogin(s.dev, s, okLogin());
    expect(r.status).toBe(200);
    const login = r.json.login as Record<string, unknown>;
    expect(login.status).toBe("pending");
    expect(login.role_name).toBe(`ix_${s.dev.id.replaceAll("-", "").slice(-12)}`);
    const [row] = await db()
      .select()
      .from(dbLogins)
      .where(eq(dbLogins.id, login.id as string));
    expect(row?.sealedVerifier?.toString("base64")).toBe(blob); // stored
    expect(row?.keyId).toBe("testkey1");
    const j1 = await jobsOf(s, "db_access_login");
    expect(j1).toHaveLength(1);
    expect(j1[0]?.payload).toEqual({ login_id: login.id });
    expect(j1[0]?.requestedBy).toBe(s.dev.id);

    // A new password: same login, a new job, status back to pending, time moves.
    await db()
      .update(dbLogins)
      .set({ status: "ready" })
      .where(eq(dbLogins.id, row?.id as string));
    const other = Buffer.from(sodium.crypto_box_seal("x".repeat(70), kp.publicKey)).toString(
      "base64",
    );
    const r2 = await putLogin(s.dev, s, { access: "read", sealed_verifier: other });
    expect(r2.status).toBe(200);
    expect((r2.json.login as { id: string }).id).toBe(login.id);
    expect((r2.json.login as { status: string }).status).toBe("pending");
    const [row2] = await db()
      .select()
      .from(dbLogins)
      .where(eq(dbLogins.id, row?.id as string));
    expect(row2?.sealedVerifier?.toString("base64")).toBe(other);
    expect(await jobsOf(s, "db_access_login")).toHaveLength(2);
    expect(await db().select().from(dbLogins).where(eq(dbLogins.userId, s.dev.id))).toHaveLength(1);
  });

  it("refuses junk verifiers, a rotated key, a database that is not ready, and unconfigured servers", async () => {
    const s = await setup();
    for (const bad of [
      "",
      "not base64!!",
      "AAAA",
      Buffer.from("short").toString("base64"),
      Buffer.alloc(2000).toString("base64"),
      blob.slice(0, -1), // wrong padding/length
      `${blob}\n`,
    ]) {
      const r = await putLogin(s.dev, s, { access: "read", sealed_verifier: bad });
      expect(r.status, bad.slice(0, 20)).toBe(400);
    }
    expect((await putLogin(s.dev, s, { access: "admin", sealed_verifier: blob })).status).toBe(400);
    expect((await putLogin(s.dev, s, { sealed_verifier: blob })).status).toBe(400);
    expect((await putLogin(s.dev, s, { ...okLogin(), key_id: "oldkey" })).status).toBe(409);
    expect((await putLogin(s.dev, s, { ...okLogin(), key_id: "testkey1" })).status).toBe(200);

    const creating = await insertDb(s.project.id, {
      status: "creating",
      sealedPassword: null,
      sealedRoPassword: null,
      sealedRwPassword: null,
      keyId: null,
      imageRef: null,
    });
    const nb = `/api/projects/${s.project.slug}/databases/${creating.slug}/access`;
    const r = await request(s.dev, "PUT", `${nb}/login`, okLogin());
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("not_ready");

    delete process.env.DESKTOP_ACCESS_HOST_SUFFIX;
    const off = await request(s.dev, "GET", s.base);
    expect(off.status).toBe(200);
    expect(off.json.desktop_configured).toBe(false);
    expect(off.json.host).toBeNull();
    const refused = await putLogin(s.dev2, s, okLogin());
    expect(refused.status).toBe(503);
    expect(refused.json.error).toBe("not_configured");
    expect((await openWin(s.dev, s)).status).toBe(503);
  });

  it("no agent key published: 503", async () => {
    const s = await setup();
    await db().delete(platformKeys).where(eq(platformKeys.name, AGENT_KEY_NAME));
    const r = await putLogin(s.dev, s, okLogin());
    expect(r.status).toBe(503);
    expect(r.json.error).toBe("agent_key_missing");
  });

  it("TTL: 15 to 1440 whole minutes, default 60", async () => {
    const s = await setup();
    await readyLogin(s, s.dev);
    for (const ttl of [14, 0, -1, 1441, 100000, 60.5, "60", null]) {
      const r = await openWin(s.dev, s, { ttl_minutes: ttl });
      expect(r.status, String(ttl)).toBe(400);
    }
    expect((await openWin(s.dev, s, "x")).status).toBe(400);
    const near = (iso: unknown, mins: number) =>
      Math.abs(new Date(iso as string).getTime() - Date.now() - mins * 60_000) < 30_000;
    const def = await openWin(s.dev, s, {});
    expect(def.status).toBe(201);
    expect(near(def.json.expires_at, 60)).toBe(true);
    const min = await openWin(s.dev, s, { ttl_minutes: 15 });
    expect(min.status).toBe(201);
    expect(near(min.json.expires_at, 15)).toBe(true);
    const max = await openWin(s.dev, s, { ttl_minutes: 1440 });
    expect(max.status).toBe(201);
    expect(near(max.json.expires_at, 1440)).toBe(true);
  });

  it("a window needs a ready login; the answer has the non-secret connect details", async () => {
    const s = await setup();
    expect((await openWin(s.dev, s)).status).toBe(409); // no login
    const put = await putLogin(s.dev, s, okLogin());
    const loginId = (put.json.login as { id: string }).id;
    const pending = await openWin(s.dev, s);
    expect(pending.status).toBe(409);
    expect(pending.json.error).toBe("login_not_ready");
    await db().update(dbLogins).set({ status: "ready" }).where(eq(dbLogins.id, loginId));
    const w = await openWin(s.dev, s, { ttl_minutes: 45 });
    expect(w.status).toBe(201);
    const role = `ix_${s.dev.id.replaceAll("-", "").slice(-12)}`;
    expect(w.json).toMatchObject({
      status: "requested",
      role_name: role,
      host: `${s.d.label}.platform.test`,
      local_port_hint: 15432,
      connect: {
        kind: "postgres",
        host: `${s.d.label}.platform.test`,
        local_port_hint: 15432,
        username: role,
        database: "app",
      },
    });
    const opens = await jobsOf(s, "db_access_open");
    expect(opens.map((j) => j.payload)).toEqual([{ window_id: w.json.id }]);
    const poll = await request(s.dev, "GET", `${s.base}/windows/${w.json.id}`);
    expect(poll.status).toBe(200);
    expect(poll.json.window).toMatchObject({ id: w.json.id, status: "requested", access: "read" });
  });

  it("a Redis database reports the Redis port and no database name", async () => {
    const s = await setup();
    const rd = await insertDb(s.project.id, {
      kind: "redis",
      version: "7",
      sealedAdminPassword: Buffer.from("A"),
    });
    const base = `/api/projects/${s.project.slug}/databases/${rd.slug}/access`;
    const r = await request(s.dev, "PUT", `${base}/login`, okLogin());
    await db()
      .update(dbLogins)
      .set({ status: "ready" })
      .where(eq(dbLogins.id, (r.json.login as { id: string }).id));
    const w = await request(s.dev, "POST", `${base}/windows`, {});
    expect(w.status).toBe(201);
    expect(w.json.local_port_hint).toBe(16379);
    expect((w.json.connect as { database: unknown }).database).toBeNull();
    const state = await request(s.dev, "GET", base);
    expect(state.json.kind).toBe("redis");
    expect(state.json.local_port_hint).toBe(16379);
  });

  it("GET shows my email, host, port hint and whether desktop access is configured", async () => {
    const s = await setup();
    await db()
      .update((await import("@server/db")).users)
      .set({ email: "  Dev.Person@Example.COM " })
      .where(eq((await import("@server/db")).users.id, s.dev.id));
    const r = await request(s.dev, "GET", s.base);
    expect(r.status).toBe(200);
    expect(r.json).toMatchObject({
      email: "dev.person@example.com",
      kind: "postgres",
      desktop_configured: true,
      host: `${s.d.label}.platform.test`,
      local_port_hint: 15432,
      login: null,
      window: null,
      all: null,
    });
    await readyLogin(s, s.dev);
    const again = await request(s.dev, "GET", s.base);
    expect(again.json.login).toMatchObject({ status: "ready", access: "read" });
    for (const bad of ["not a host", "platform", "-x.com", ""]) {
      process.env.DESKTOP_ACCESS_HOST_SUFFIX = bad;
      expect((await request(s.dev, "GET", s.base)).json.desktop_configured, bad).toBe(false);
    }
  });

  it("concurrent window opens leave exactly one open window", async () => {
    const s = await setup();
    const loginId = await readyLogin(s, s.dev);
    const results = await Promise.all(Array.from({ length: 10 }, () => openWin(s.dev, s, {})));
    expect(results.map((r) => r.status)).toEqual(Array(10).fill(201));
    expect(await liveWindows(loginId)).toHaveLength(1);
    const all = await db()
      .select({ status: dbAccessWindows.status, reason: dbAccessWindows.closedReason })
      .from(dbAccessWindows)
      .where(eq(dbAccessWindows.loginId, loginId));
    expect(all).toHaveLength(10);
    expect(all.filter((w) => w.status === "closed").every((w) => w.reason === "replaced")).toBe(
      true,
    );
    // The state shows exactly one.
    const st = await request(s.dev, "GET", s.base);
    expect((st.json.window as { id: string }).id).toBe(
      (await liveWindows(loginId))[0]?.id as string,
    );
  });

  it("concurrent first PUTs make one login", async () => {
    const s = await setup();
    const rs = await Promise.all(Array.from({ length: 6 }, () => putLogin(s.dev, s, okLogin())));
    expect(rs.map((r) => r.status)).toEqual(Array(6).fill(200));
    expect(await db().select().from(dbLogins).where(eq(dbLogins.userId, s.dev.id))).toHaveLength(1);
  });
});

describe("desktop access API: no secret leaves", () => {
  it("never returns, logs or audits the verifier", async () => {
    const logs: string[] = [];
    const sink = (...a: unknown[]) => {
      logs.push(a.map(String).join(" "));
    };
    vi.spyOn(console, "log").mockImplementation(sink);
    vi.spyOn(console, "error").mockImplementation(sink);
    vi.spyOn(console, "warn").mockImplementation(sink);
    const s = await setup();
    const bodies: string[] = [];
    const track = <T extends { json: Record<string, unknown> }>(r: T) => {
      bodies.push(JSON.stringify(r.json));
      return r;
    };
    track(await putLogin(s.dev, s, okLogin()));
    const [l] = await db().select().from(dbLogins).where(eq(dbLogins.userId, s.dev.id));
    await db()
      .update(dbLogins)
      .set({ status: "ready" })
      .where(eq(dbLogins.id, l?.id as string));
    track(await putLogin(s.dev, s, { ...okLogin(), junk: blob }));
    track(await putLogin(s.dev, s, { access: "read", sealed_verifier: `${blob}!` }));
    track(await putLogin(s.viewer, s, okLogin()));
    track(await request(s.dev, "GET", s.base));
    track(await request(s.owner, "GET", s.base));
    await db()
      .update(dbLogins)
      .set({ status: "ready" })
      .where(eq(dbLogins.id, l?.id as string));
    const w = track(await openWin(s.dev, s, {}));
    track(await request(s.dev, "GET", `${s.base}/windows/${w.json.id}`));
    track(await request(s.owner, "GET", `${s.base}/windows/${w.json.id}`));
    track(await request(s.dev, "DELETE", `${s.base}/windows/${w.json.id}`));
    track(await request(s.dev, "DELETE", `${s.base}/login`));
    // Cross-site and oversize refusals.
    const big = await api.request(`${s.base}/login`, {
      method: "PUT",
      headers: { origin: PANEL, cookie: s.dev.cookie, "content-type": "application/json" },
      body: JSON.stringify({ access: "read", sealed_verifier: "A".repeat(20000) }),
    });
    expect(big.status).toBe(413);

    const all = [...bodies, ...logs].join("\n");
    expect(all).not.toContain(blob);
    expect(all).not.toContain(blob.slice(0, 24));
    expect(all).not.toContain(SCRAM);
    // (the 400 names the field sealed_verifier, never its value)
    expect(all.toLowerCase()).not.toMatch(/"verifier"|"password"/);
    // The audit rows and job payloads hold ids and levels only.
    const audits = await db()
      .select()
      .from(auditLog)
      .where(
        and(eq(auditLog.projectId, s.project.id), sql`${auditLog.action} like 'database.access.%'`),
      );
    expect(audits.length).toBeGreaterThanOrEqual(4);
    const j = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    const stored = JSON.stringify([audits, j]);
    expect(stored).not.toContain(blob.slice(0, 24));
    expect(stored.toLowerCase()).not.toMatch(/verifier/);
    // The verifier is stored on the row and nowhere else.
    expect(l?.sealedVerifier).not.toBeNull();
  });

  it("audits who asked, with ids, levels and role names", async () => {
    const s = await setup();
    await readyLogin(s, s.dev);
    const w = await openWin(s.dev, s, { ttl_minutes: 20 });
    await request(s.owner, "DELETE", `${s.base}/windows/${w.json.id}`);
    const rows = await db()
      .select()
      .from(auditLog)
      .where(
        and(eq(auditLog.projectId, s.project.id), sql`${auditLog.action} like 'database.access.%'`),
      );
    const by = Object.fromEntries(rows.map((r) => [r.action, r]));
    expect(by["database.access.login_requested"]?.actorId).toBe(s.dev.id);
    expect(by["database.access.window_requested"]?.metadata).toMatchObject({
      access: "read",
      ttl_minutes: 20,
      window_id: w.json.id,
    });
    expect(by["database.access.window_close_requested"]?.actorId).toBe(s.owner.id);
    expect(by["database.access.window_close_requested"]?.metadata).toMatchObject({ by: "admin" });
  });
});

describe("desktop access API: the cross-site guard covers the new routes", () => {
  it("refuses PUT, POST and DELETE from another origin, no origin, or same-site", async () => {
    const s = await setup();
    const id = await readyLogin(s, s.dev);
    const w = await openWin(s.dev, s, {});
    const cases: Array<[string, string, unknown]> = [
      ["PUT", `${s.base}/login`, okLogin()],
      ["DELETE", `${s.base}/login`, undefined],
      ["POST", `${s.base}/windows`, {}],
      ["DELETE", `${s.base}/windows/${w.json.id}`, undefined],
    ];
    const heads: Record<string, string>[] = [
      { origin: "https://evil.platform.test" },
      { origin: "null" },
      { "sec-fetch-site": "same-site" },
      {},
    ];
    const before = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    for (const [m, path, body] of cases) {
      for (const h of heads) {
        const res = await api.request(path, {
          method: m,
          headers: {
            cookie: s.dev.cookie,
            ...(body === undefined ? {} : { "content-type": "application/json" }),
            ...h,
          },
          body: body === undefined ? undefined : JSON.stringify(body),
        });
        expect(res.status, `${m} ${path} ${JSON.stringify(h)}`).toBe(403);
        expect(((await res.json()) as { reason?: string }).reason).toBe("cross_site");
      }
    }
    const after = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    expect(after).toHaveLength(before.length);
    expect(await liveWindows(id)).toHaveLength(1);
  });
});

describe("GET /api/platform/agent-key", () => {
  it("gives the public key to any member, never to outsiders or strangers", async () => {
    const s = await setup();
    const lonely = await makeUser();
    const r = await request(s.viewer, "GET", "/api/platform/agent-key");
    expect(r.status).toBe(200);
    expect(r.json.keyId).toBe("testkey1");
    expect(Buffer.from(r.json.publicKey as string, "base64")).toEqual(Buffer.from(kp.publicKey));
    expect(Object.keys(r.json).sort()).toEqual(["keyId", "publicKey"]);
    expect(JSON.stringify(r.json)).not.toContain(Buffer.from(kp.privateKey).toString("base64"));
    expect((await request(s.dev, "GET", "/api/platform/agent-key")).status).toBe(200);
    expect((await request(lonely, "GET", "/api/platform/agent-key")).status).toBe(403);
    expect((await request(null, "GET", "/api/platform/agent-key")).status).toBe(401);
    const pa = await makeUser({ admin: true });
    expect((await request(pa, "GET", "/api/platform/agent-key")).status).toBe(200);
    await db().delete(platformKeys).where(eq(platformKeys.name, AGENT_KEY_NAME));
    expect((await request(s.dev, "GET", "/api/platform/agent-key")).status).toBe(503);
  });
});

// Keep the projects import honest for the cascade check below.
describe("cleanup", () => {
  it("deleting the database removes logins and windows", async () => {
    const s = await setup();
    const id = await readyLogin(s, s.dev);
    await openWin(s.dev, s, {});
    await db().delete(databases).where(eq(databases.id, s.d.id));
    expect(await db().select().from(dbLogins).where(eq(dbLogins.id, id))).toEqual([]);
    expect(await db().select().from(projects).where(eq(projects.id, s.project.id))).toHaveLength(1);
  });
});

describe("desktop access API: bursts and unsafe emails", () => {
  it("rate-limits one user's logins and windows, after the permission check", async () => {
    const s = await setup();
    // A viewer is refused before the limit is looked at.
    for (let i = 0; i < 25; i++) expect((await putLogin(s.viewer, s, okLogin())).status).toBe(403);
    const login = await readyLogin(s, s.dev);
    const codes: number[] = [];
    for (let i = 0; i < 22; i++) codes.push((await putLogin(s.dev, s, okLogin())).status);
    expect(codes.at(-1)).toBe(429);
    const r = await putLogin(s.dev, s, okLogin());
    expect(r.status).toBe(429);
    expect(r.json.error).toBe("rate_limited");
    // Another user is not affected.
    expect((await putLogin(s.dev2, s, okLogin())).status).toBe(200);
    // Windows have a limit of their own.
    await db().update(dbLogins).set({ status: "ready" }).where(eq(dbLogins.id, login));
    const w: number[] = [];
    for (let i = 0; i < 22; i++) w.push((await openWin(s.dev, s, {})).status);
    expect(w.slice(0, 20)).toEqual(Array(20).fill(201));
    expect(w.slice(20)).toEqual([429, 429]);
  });

  it("queues one open job for a burst of windows, pointed at the newest", async () => {
    const s = await setup();
    const loginId = await readyLogin(s, s.dev);
    const results = await Promise.all(Array.from({ length: 8 }, () => openWin(s.dev, s, {})));
    expect(results.map((r) => r.status)).toEqual(Array(8).fill(201));
    const queued = (await jobsOf(s, "db_access_open")).filter((j) => j.status === "queued");
    expect(queued).toHaveLength(1);
    const live = await liveWindows(loginId);
    expect(live).toHaveLength(1);
    const payload = queued[0]?.payload as { window_id: string };
    expect(payload.window_id).toBe(live[0]?.id);
    // A job that already started is not touched: the next window gets its own job.
    await db()
      .update(jobs)
      .set({ status: "running" })
      .where(eq(jobs.id, queued[0]?.id as number));
    expect((await openWin(s.dev, s, {})).status).toBe(201);
    expect(await jobsOf(s, "db_access_open")).toHaveLength(2);
  });

  it("queues one set-up job while the login is still waiting for it", async () => {
    const s = await setup();
    expect((await putLogin(s.dev, s, okLogin())).status).toBe(200);
    expect((await putLogin(s.dev, s, okLogin("read"))).status).toBe(200);
    expect(await jobsOf(s, "db_access_login")).toHaveLength(1);
    // Once the first has started, a new password needs its own job.
    await db()
      .update(jobs)
      .set({ status: "running" })
      .where(and(eq(jobs.type, "db_access_login"), eq(jobs.projectId, s.project.id)));
    expect((await putLogin(s.dev, s, okLogin())).status).toBe(200);
    expect(await jobsOf(s, "db_access_login")).toHaveLength(2);
  });

  it("refuses an account email that is not plain ASCII, before anything is written", async () => {
    const s = await setup();
    const { users } = await import("@server/db");
    await db().update(users).set({ email: "victim@gmaİl.com" }).where(eq(users.id, s.dev.id));
    const r = await putLogin(s.dev, s, okLogin());
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("email_not_supported");
    const w = await openWin(s.dev, s, {});
    expect(w.status).toBe(409);
    expect(w.json.error).toBe("email_not_supported");
    expect(await db().select().from(dbLogins).where(eq(dbLogins.userId, s.dev.id))).toEqual([]);
    expect(await jobsOf(s, "db_access_login")).toEqual([]);
  });
});

describe("desktop access API: repeated requests are merged, never refused", () => {
  const old = new Date("2020-01-01T00:00:00Z");

  it("a repeated close or removal reuses the queued job and starts it afresh", async () => {
    const s = await setup();
    const loginId = await readyLogin(s, s.dev);
    const win = await openWin(s.dev, s, {});
    expect(win.status).toBe(201);
    const wid = win.json.id as string;
    await db().update(dbAccessWindows).set({ status: "open" }).where(eq(dbAccessWindows.id, wid));
    const del = () => request(s.dev, "DELETE", `${s.base}/windows/${wid}`);
    // The first close is never refused, however many came before it for others.
    expect((await del()).status).toBe(202);
    // The queued job waited behind failures: a repeat makes it start afresh.
    await db()
      .update(jobs)
      .set({ attempts: 2, runAfter: new Date(Date.now() + 3_600_000) })
      .where(and(eq(jobs.type, "db_access_close"), eq(jobs.projectId, s.project.id)));
    for (let i = 0; i < 30; i++) expect((await del()).status).toBe(202);
    const closes = await jobsOf(s, "db_access_close");
    expect(closes).toHaveLength(1);
    expect(closes[0]?.attempts).toBe(0);
    expect((closes[0]?.runAfter ?? old).getTime()).toBeLessThanOrEqual(Date.now() + 1000);
    // Removal of the login: the same.
    const rm = () => request(s.dev, "DELETE", `${s.base}/login`);
    for (let i = 0; i < 30; i++) expect((await rm()).status).toBe(202);
    const removals = await jobsOf(s, "db_access_remove");
    expect(removals).toHaveLength(1);
    expect(removals[0]?.payload).toEqual({ login_id: loginId });
  });

  it("a queued job that is reused for another window or password starts afresh too", async () => {
    const s = await setup();
    await readyLogin(s, s.dev);
    expect((await openWin(s.dev, s, {})).status).toBe(201);
    await db()
      .update(jobs)
      .set({ attempts: 2, runAfter: new Date(Date.now() + 3_600_000) })
      .where(and(eq(jobs.type, "db_access_open"), eq(jobs.projectId, s.project.id)));
    expect((await openWin(s.dev, s, {})).status).toBe(201);
    const opens = (await jobsOf(s, "db_access_open")).filter((j) => j.status === "queued");
    expect(opens).toHaveLength(1);
    expect(opens[0]?.attempts).toBe(0);
    expect((opens[0]?.runAfter ?? old).getTime()).toBeLessThanOrEqual(Date.now() + 1000);

    const t = await setup();
    expect((await putLogin(t.dev, t, okLogin())).status).toBe(200);
    await db()
      .update(jobs)
      .set({ attempts: 2, runAfter: new Date(Date.now() + 3_600_000) })
      .where(and(eq(jobs.type, "db_access_login"), eq(jobs.projectId, t.project.id)));
    expect((await putLogin(t.dev, t, okLogin())).status).toBe(200);
    const logins = await jobsOf(t, "db_access_login");
    expect(logins).toHaveLength(1);
    expect(logins[0]?.attempts).toBe(0);
    expect((logins[0]?.runAfter ?? old).getTime()).toBeLessThanOrEqual(Date.now() + 1000);
  });
});
