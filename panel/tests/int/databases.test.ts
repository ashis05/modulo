import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  builds,
  databaseLinks,
  databases,
  db,
  deployments,
  envVars,
  githubInstallations,
  githubRepos,
  jobs,
  projectBackupTargets,
  projects,
} from "@server/db";
import { and, eq, inArray, sql } from "drizzle-orm";
import { afterEach, describe, expect, it } from "vitest";
import { ROTATION_MARKER } from "../../src/server/routes/databases";
import { makeProject, makeUser, request, type TestUser, tag } from "./helpers";

const rid = () => randomInt(1_000_000, 2_000_000_000);
const projectIds: string[] = [];

// The platform limits are global, so every test removes what it made.
afterEach(async () => {
  if (projectIds.length) {
    await db().delete(databases).where(inArray(databases.projectId, projectIds));
  }
  projectIds.length = 0;
});

async function makeApp(projectId: string, slug = `app-${tag()}`) {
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
  return { id: row?.id as string, slug };
}

// An app with one live deployment, so a redeploy has something to run.
async function makeLiveApp(projectId: string) {
  const app = await makeApp(projectId);
  const [b] = await db()
    .insert(builds)
    .values({
      appId: app.id,
      commitSha: "a".repeat(40),
      trigger: "push",
      status: "succeeded",
      imageRef: `127.0.0.1:5000/p/${app.slug}:aaaa`,
    })
    .returning({ id: builds.id });
  const [d] = await db()
    .insert(deployments)
    .values({
      appId: app.id,
      buildId: b?.id as string,
      trigger: "push",
      status: "live",
      imageRef: `127.0.0.1:5000/p/${app.slug}:aaaa`,
      startedAt: new Date(Date.now() - 60_000),
      liveAt: new Date(Date.now() - 50_000),
    })
    .returning({ id: deployments.id });
  await db()
    .update(apps)
    .set({ currentDeploymentId: d?.id as string })
    .where(eq(apps.id, app.id));
  return app;
}

async function setup() {
  const owner = await makeUser();
  const admin = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const platformAdmin = await makeUser({ admin: true });
  const project = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  projectIds.push(project.id);
  return {
    owner,
    admin,
    dev,
    viewer,
    outsider,
    platformAdmin,
    project,
    url: `/api/projects/${project.slug}/databases`,
  };
}

type Setup = Awaited<ReturnType<typeof setup>>;
const name = () => `db-${tag()}`;
const create = (u: TestUser | null, s: Setup, body: Record<string, unknown> = {}) =>
  request(u, "POST", s.url, { name: name(), kind: "postgres", version: "18", ...body });

// Inserts a row directly (any status), for states the API cannot reach.
async function insertDb(
  projectId: string,
  o: Partial<typeof databases.$inferInsert> & { sealed?: boolean } = {},
) {
  const { sealed, ...rest } = o;
  const secret = Buffer.from("SEALED-SECRET-BYTES");
  const [row] = await db()
    .insert(databases)
    .values({
      projectId,
      slug: name(),
      kind: "postgres",
      version: "18",
      memoryMb: 64,
      cpuMillis: 100,
      diskQuotaMb: 128,
      ...(sealed
        ? {
            status: "ready",
            sealedPassword: secret,
            sealedRoPassword: secret,
            sealedRwPassword: secret,
            keyId: "key-SECRET-ID",
            imageRef: "registry/img@sha256:abc",
          }
        : {}),
      ...rest,
    })
    .returning({ id: databases.id, slug: databases.slug });
  return row as { id: string; slug: string };
}

const jobsFor = (databaseId: string) =>
  db().select().from(jobs).where(sql`${jobs.payload}->>'database_id' = ${databaseId}`);

describe("databases API: roles", () => {
  it("viewer reads only; developer creates, restarts and links; admin rotates; owner deletes", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const made = await create(s.dev, s, { name: "main" });
    expect(made.status).toBe(201);
    expect(made.json.status).toBe("creating");
    expect(made.json.name).toBe("main");
    expect(made.json.quotaMb).toBe(2048);
    expect(made.json.sourceApp).toBeNull();
    const base = `${s.url}/main`;
    // The job the agent will pick up, and nothing else in its payload.
    const q = await jobsFor(made.json.id as string);
    expect(q).toHaveLength(1);
    expect(q[0]?.type).toBe("database_create");
    expect(q[0]?.requestedBy).toBe(s.dev.id);
    expect(q[0]?.payload).toEqual({ database_id: made.json.id });

    // viewer
    expect((await request(s.viewer, "GET", s.url)).status).toBe(200);
    expect((await request(s.viewer, "GET", `${s.url}/options`)).status).toBe(200);
    expect((await create(s.viewer, s)).status).toBe(403);
    for (const [m, p, b] of [
      ["POST", `${base}/retry`],
      ["POST", `${base}/restart`],
      ["POST", `${base}/rotate-password`],
      ["POST", `${base}/redeploy-linked`],
      ["PUT", `${base}/links/${app.slug}`, {}],
      ["DELETE", `${base}/links/${app.slug}`],
      ["DELETE", base, { confirm: "main" }],
    ] as const) {
      expect((await request(s.viewer, m, p, b)).status, `viewer ${m} ${p}`).toBe(403);
    }

    // developer: link yes, rotate and delete no
    expect((await request(s.dev, "PUT", `${base}/links/${app.slug}`, {})).status).toBe(200);
    expect((await request(s.dev, "POST", `${base}/rotate-password`)).status).toBe(403);
    expect((await request(s.dev, "DELETE", base, { confirm: "main" })).status).toBe(403);
    expect((await request(s.dev, "POST", `${base}/redeploy-linked`)).status).toBe(202);
    expect((await request(s.dev, "DELETE", `${base}/links/${app.slug}`)).status).toBe(200);

    // an admin cannot delete either (database.delete is owner)
    expect((await request(s.admin, "DELETE", base, { confirm: "main" })).status).toBe(403);
    expect((await request(s.admin, "GET", s.url)).status).toBe(200);

    // not restartable until it has secrets
    expect((await request(s.dev, "POST", `${base}/restart`)).status).toBe(409);
    await db()
      .update(databases)
      .set({
        status: "ready",
        sealedPassword: Buffer.from("x"),
        sealedRoPassword: Buffer.from("x"),
        sealedRwPassword: Buffer.from("x"),
        keyId: "k",
        imageRef: "r@sha256:1",
      })
      .where(eq(databases.id, made.json.id as string));
    const re = await request(s.dev, "POST", `${base}/restart`);
    expect(re.status).toBe(200);
    expect(re.json.status).toBe("restarting");
    await db()
      .update(databases)
      .set({ status: "error", error: "boom" })
      .where(eq(databases.id, made.json.id as string));
    const retry = await request(s.dev, "POST", `${base}/retry`);
    expect(retry.status).toBe(200);
    expect(retry.json.status).toBe("creating");
    expect(retry.json.error).toBeNull();
    // The rotation marker survives restart and retry and is never shown as an error.
    const id = made.json.id as string;
    const marker = ROTATION_MARKER;
    await db()
      .update(databases)
      .set({ status: "ready", error: marker })
      .where(eq(databases.id, id));
    const shown = await request(s.dev, "GET", `/api/projects/${s.project.slug}/databases`);
    const shownRow = (shown.json.databases as Record<string, unknown>[]).find((d) => d.id === id);
    expect(shownRow?.error).toBeNull();
    expect(shownRow?.rotationPending).toBe(true);
    expect((await request(s.dev, "POST", `${base}/restart`)).status).toBe(200);
    const [kept] = await db()
      .select({ e: databases.error })
      .from(databases)
      .where(eq(databases.id, id));
    expect(kept?.e).toBe(marker);
    await db().update(databases).set({ status: "error" }).where(eq(databases.id, id));
    expect((await request(s.dev, "POST", `${base}/retry`)).status).toBe(200);
    const [kept2] = await db()
      .select({ e: databases.error })
      .from(databases)
      .where(eq(databases.id, id));
    expect(kept2?.e).toBe(marker);
    await db().update(databases).set({ status: "error", error: null }).where(eq(databases.id, id));
    await request(s.dev, "POST", `${base}/retry`);
    // retry only from error
    expect((await request(s.dev, "POST", `${base}/retry`)).status).toBe(409);

    // owner deletes: needs the slug typed
    expect((await request(s.owner, "DELETE", base, { confirm: "nope" })).status).toBe(400);
    expect((await request(s.owner, "DELETE", base, {})).status).toBe(400);
    expect((await request(s.owner, "DELETE", base, { confirm: "main" })).status).toBe(202);
    const [row] = await db()
      .select({ status: databases.status })
      .from(databases)
      .where(eq(databases.id, made.json.id as string));
    expect(row?.status).toBe("deleting");
    const types = (await jobsFor(made.json.id as string)).map((j) => j.type);
    expect(types).toContain("database_delete");

    // platform admins (not members) pass every check, delete included
    const other = await create(s.owner, s, { name: "other" });
    expect(other.status).toBe(201);
    expect(
      (await request(s.platformAdmin, "DELETE", `${s.url}/other`, { confirm: "other" })).status,
    ).toBe(202);

    const actions = (
      await db()
        .select({ a: auditLog.action })
        .from(auditLog)
        .where(eq(auditLog.projectId, s.project.id))
    ).map((r) => r.a);
    for (const a of [
      "database.created",
      "database.linked",
      "database.unlinked",
      "database.restarted",
      "database.deleted",
    ]) {
      expect(actions).toContain(a);
    }
  });

  it("outsiders get 404 before any validation, anonymous gets 401", async () => {
    const s = await setup();
    const d = await insertDb(s.project.id);
    const base = `${s.url}/${d.slug}`;
    expect((await request(s.outsider, "GET", s.url)).status).toBe(404);
    expect((await request(s.outsider, "GET", `${s.url}/options`)).status).toBe(404);
    expect((await request(s.outsider, "POST", s.url, { name: "!!", kind: "x" })).status).toBe(404);
    for (const [m, p, b] of [
      ["POST", `${base}/retry`],
      ["POST", `${base}/restart`],
      ["POST", `${base}/rotate-password`],
      ["POST", `${base}/redeploy-linked`],
      ["PUT", `${base}/links/x`, { envKey: "!!" }],
      ["DELETE", `${base}/links/x`],
      ["DELETE", base, {}],
    ] as const) {
      expect((await request(s.outsider, m, p, b)).status, `${m} ${p}`).toBe(404);
    }
    expect((await request(null, "GET", s.url)).status).toBe(401);
    expect(await jobsFor(d.id)).toHaveLength(0);
  });

  it("a database of another project is 404 on every route", async () => {
    const a = await setup();
    const b = await setup();
    const theirs = await insertDb(b.project.id, { sealed: true });
    const app = await makeApp(a.project.id);
    const base = `${a.url}/${theirs.slug}`;
    for (const [m, p, body] of [
      ["POST", `${base}/retry`],
      ["POST", `${base}/restart`],
      ["POST", `${base}/rotate-password`],
      ["POST", `${base}/redeploy-linked`],
      ["PUT", `${base}/links/${app.slug}`, {}],
      ["DELETE", `${base}/links/${app.slug}`],
      ["DELETE", base, { confirm: theirs.slug }],
    ] as const) {
      expect((await request(a.owner, m, p, body)).status, `${m} ${p}`).toBe(404);
    }
    // And nothing changed over there.
    expect(await jobsFor(theirs.id)).toHaveLength(0);
    const [row] = await db().select().from(databases).where(eq(databases.id, theirs.id));
    expect(row?.status).toBe("ready");
    expect((await request(a.owner, "GET", a.url)).json.databases).toEqual([]);
  });
});

describe("databases API: create and limits", () => {
  it("options list the versions, defaults and limits", async () => {
    const s = await setup();
    const r = await request(s.viewer, "GET", `${s.url}/options`);
    expect(r.status).toBe(200);
    const kinds = r.json.kinds as Record<string, { versions: string[]; memoryMb: number }>;
    expect(kinds.postgres?.versions).toEqual(["18", "17"]);
    expect(r.json.versions).toEqual({ postgres: ["18", "17"], redis: ["7", "8"] });
    expect(kinds.redis?.versions).toEqual(["7", "8"]);
    expect((r.json.limits as Record<string, number>).perProject).toBe(4);
  });

  it("validates input, versions, names and duplicates", async () => {
    const s = await setup();
    expect((await create(s.dev, s, { name: "Bad Name" })).status).toBe(400);
    expect((await create(s.dev, s, { name: "modulo-x" })).status).toBe(400);
    expect((await create(s.dev, s, { name: "modulo-x" })).status).toBe(400);
    expect((await create(s.dev, s, { name: "a--b" })).status).toBe(400);
    expect((await create(s.dev, s, { kind: "mysql" })).status).toBe(400);
    const v = await create(s.dev, s, { version: "99" });
    expect(v.status).toBe(400);
    expect(v.json.error).toBe("invalid_version");
    expect((await create(s.dev, s, { kind: "redis", version: "18" })).status).toBe(400);
    expect((await create(s.dev, s, { kind: "redis", version: "7" })).status).toBe(201);
    expect((await create(s.dev, s, { name: "same" })).status).toBe(201);
    const dup = await create(s.dev, s, { name: "same" });
    expect(dup.status).toBe(409);
    expect(dup.json.error).toBe("name_in_use");
    expect(typeof dup.json.message).toBe("string");
    expect(dup.json.name).toBeUndefined();
    // body size
    const big = await request(s.dev, "POST", s.url, { name: "x", pad: "x".repeat(20_000) });
    expect(big.status).toBe(413);
  });

  it("four per project, then project_limit; nothing is queued by the refused one", async () => {
    const s = await setup();
    for (let i = 0; i < 4; i++) {
      expect((await create(s.dev, s, { kind: "redis", version: "7" })).status).toBe(201);
    }
    const r = await create(s.dev, s, { kind: "redis", version: "7" });
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("project_limit");
    const list = await request(s.dev, "GET", s.url);
    expect((list.json.databases as unknown[]).length).toBe(4);
    const budget = list.json.budget as { used: number; limit: number };
    expect([budget.used, budget.limit]).toEqual([4, 4]);
  });

  it("twelve on the platform", async () => {
    const a = await setup();
    const b = await setup();
    const c = await setup();
    for (const s of [a, b, c]) {
      for (let i = 0; i < 4; i++) {
        expect((await create(s.owner, s, { kind: "redis", version: "7" })).status).toBe(201);
      }
    }
    const d = await setup();
    const r = await create(d.owner, d, { kind: "redis", version: "7" });
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("platform_limit");
  });

  it("the disk budget and the memory budget", async () => {
    // 5 x 2 GB postgres fills the 10 GB disk budget; the sixth is refused.
    const s = await setup();
    const t = await setup();
    for (const x of [s, s, s, t, t]) {
      expect((await create(x.owner, x)).status).toBe(201);
    }
    const disk = await create(t.owner, t);
    expect(disk.status).toBe(409);
    expect(disk.json.error).toBe("disk_budget");
  });

  it("memory budget (small-disk rows that hold the memory)", async () => {
    const s = await setup();
    await insertDb(s.project.id, { memoryMb: 2048, diskQuotaMb: 128 });
    await insertDb(s.project.id, { memoryMb: 2048, diskQuotaMb: 128 });
    const r = await create(s.owner, s, { kind: "redis", version: "7" });
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("memory_budget");
  });
});

describe("databases API: links", () => {
  it("default variable names, explicit names, and collisions both ways", async () => {
    const s = await setup();
    const web = await makeApp(s.project.id);
    const worker = await makeApp(s.project.id);

    const pg = await create(s.dev, s, {
      name: "main",
      links: [{ app: web.slug }, { app: worker.slug, envKey: "WORKER_DB" }],
    });
    expect(pg.status).toBe(201);
    const links = pg.json.links as { app: string; envKey: string }[];
    expect(links.find((l) => l.app === web.slug)?.envKey).toBe("DATABASE_URL");
    expect(links.find((l) => l.app === worker.slug)?.envKey).toBe("WORKER_DB");

    // second Postgres on the same app: <NAME>_URL; Redis: REDIS_URL
    expect(
      (await request(s.dev, "POST", s.url, { name: "stats-db", kind: "postgres", version: "18" }))
        .status,
    ).toBe(201);
    const second = await request(s.dev, "PUT", `${s.url}/stats-db/links/${web.slug}`, {});
    expect(second.json.envKey).toBe("STATS_DB_URL");
    expect(
      (await request(s.dev, "POST", s.url, { name: "cache", kind: "redis", version: "7" })).status,
    ).toBe(201);
    const redis = await request(s.dev, "PUT", `${s.url}/cache/links/${web.slug}`, {});
    expect(redis.json.envKey).toBe("REDIS_URL");

    // renaming keeps one link
    const renamed = await request(s.dev, "PUT", `${s.url}/main/links/${web.slug}`, {
      envKey: "PG",
    });
    expect(renamed.status).toBe(200);
    expect(renamed.json.envKey).toBe("PG");
    // same name on the same app, other database
    const clash = await request(s.dev, "PUT", `${s.url}/cache/links/${web.slug}`, { envKey: "PG" });
    expect(clash.status).toBe(409);
    expect(clash.json.error).toBe("env_key_in_use");
    // reserved names are refused by input validation
    expect(
      (await request(s.dev, "PUT", `${s.url}/main/links/${web.slug}`, { envKey: "PORT" })).status,
    ).toBe(400);
    expect(
      (await request(s.dev, "PUT", `${s.url}/main/links/${web.slug}`, { envKey: "MODULO_X" }))
        .status,
    ).toBe(400);
    expect(
      (await request(s.dev, "PUT", `${s.url}/main/links/${web.slug}`, { envKey: "MODULO_X" }))
        .status,
    ).toBe(400);

    // env var first (project level and app level), then a link: refused
    await db()
      .insert(envVars)
      .values({
        projectId: s.project.id,
        appId: null,
        key: "SHARED_URL",
        sealedValue: Buffer.from("x"),
        keyId: "k",
      });
    const e1 = await request(s.dev, "PUT", `${s.url}/main/links/${worker.slug}`, {
      envKey: "SHARED_URL",
    });
    expect(e1.status).toBe(409);
    expect(e1.json.error).toBe("env_key_in_use");
    // the same through create
    const e2 = await create(s.dev, s, { links: [{ app: web.slug, envKey: "SHARED_URL" }] });
    expect(e2.status).toBe(409);
    expect(e2.json.error).toBe("env_key_in_use");
    // the create rolled back as a whole
    const rows = await db()
      .select({ s: databases.slug })
      .from(databases)
      .where(eq(databases.projectId, s.project.id));
    expect(rows.map((r) => r.s).sort()).toEqual(["cache", "main", "stats-db"]);

    // link first, then an env var of that name: the database refuses (trigger)
    await expect(
      db()
        .insert(envVars)
        .values({
          projectId: s.project.id,
          appId: web.id,
          key: "PG",
          sealedValue: Buffer.from("x"),
          keyId: "k",
        }),
    ).rejects.toThrow();

    // unknown or foreign app
    expect((await request(s.dev, "PUT", `${s.url}/main/links/nope`, {})).status).toBe(404);
    const other = await setup();
    const foreignApp = await makeApp(other.project.id);
    expect((await request(s.dev, "PUT", `${s.url}/main/links/${foreignApp.slug}`, {})).status).toBe(
      404,
    );
    expect((await create(s.dev, s, { links: [{ app: foreignApp.slug }] })).status).toBe(404);
    // duplicate app in one create
    expect(
      (await create(s.dev, s, { links: [{ app: web.slug }, { app: web.slug, envKey: "X" }] }))
        .status,
    ).toBe(400);

    // unlink
    expect((await request(s.dev, "DELETE", `${s.url}/main/links/${worker.slug}`)).status).toBe(200);
    expect((await request(s.dev, "DELETE", `${s.url}/main/links/${worker.slug}`)).status).toBe(404);
    const [{ n } = { n: 0 }] = await db()
      .select({ n: sql<number>`count(*)::int` })
      .from(databaseLinks)
      .where(eq(databaseLinks.appId, worker.id));
    expect(n).toBe(0);
  });

  it("needsRedeploy and redeploy-linked", async () => {
    const s = await setup();
    const live = await makeLiveApp(s.project.id);
    const idle = await makeApp(s.project.id);
    await create(s.dev, s, { name: "main" });
    const l1 = await request(s.dev, "PUT", `${s.url}/main/links/${live.slug}`, {});
    expect(l1.json.needsRedeploy).toBe(true); // link newer than the live deployment
    await request(s.dev, "PUT", `${s.url}/main/links/${idle.slug}`, {});
    const listed = (await request(s.dev, "GET", s.url)).json.databases as {
      links: { app: string; needsRedeploy: boolean }[];
    }[];
    expect(listed[0]?.links.find((l) => l.app === live.slug)?.needsRedeploy).toBe(true);
    expect(listed[0]?.links.find((l) => l.app === idle.slug)?.needsRedeploy).toBe(false);

    const r = await request(s.admin, "POST", `${s.url}/main/redeploy-linked`);
    expect(r.status).toBe(202);
    expect(r.json.queued).toEqual([live.slug]);
    expect(r.json.skipped).toEqual([{ app: idle.slug, reason: "no_live_deployment" }]);
    const deps = await db()
      .select()
      .from(deployments)
      .where(and(eq(deployments.appId, live.id), eq(deployments.trigger, "redeploy")));
    expect(deps).toHaveLength(1);
    // a second click while one is queued does not stack another
    const again = await request(s.admin, "POST", `${s.url}/main/redeploy-linked`);
    expect(again.json.queued).toEqual([]);
    expect(again.json.skipped).toContainEqual({ app: live.slug, reason: "in_progress" });
  });
});

describe("databases API: password rotation", () => {
  it("needs admin and a ready database, queues once, and exposes no password", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const d = await insertDb(s.project.id, { sealed: true });
    await db()
      .insert(databaseLinks)
      .values({ databaseId: d.id, appId: app.id, projectId: s.project.id, envKey: "DATABASE_URL" });
    const url = `${s.url}/${d.slug}/rotate-password`;
    expect((await request(s.dev, "POST", url)).status).toBe(403);
    const r = await request(s.admin, "POST", url);
    expect(r.status).toBe(202);
    expect(r.json).toEqual({ queued: true, apps: [app.slug] });
    const q = (await jobsFor(d.id)).filter((j) => j.type === "database_rotate_password");
    expect(q).toHaveLength(1);
    expect(q[0]?.payload).toEqual({ database_id: d.id });
    expect(q[0]?.requestedBy).toBe(s.admin.id);
    // a second one while the first is queued
    const dup = await request(s.owner, "POST", url);
    expect(dup.status).toBe(409);
    expect(dup.json.error).toBe("rotation_in_progress");
    // running counts too; finished does not
    await db()
      .update(jobs)
      .set({ status: "running" })
      .where(eq(jobs.id, q[0]?.id as number));
    expect((await request(s.owner, "POST", url)).status).toBe(409);
    await db()
      .update(jobs)
      .set({ status: "succeeded" })
      .where(eq(jobs.id, q[0]?.id as number));
    expect((await request(s.owner, "POST", url)).status).toBe(202);
    // not ready
    const c = await insertDb(s.project.id);
    expect((await request(s.admin, "POST", `${s.url}/${c.slug}/rotate-password`)).json.error).toBe(
      "not_ready",
    );
    const audits = await db()
      .select()
      .from(auditLog)
      .where(
        and(eq(auditLog.projectId, s.project.id), eq(auditLog.action, "database.password_rotated")),
      );
    expect(audits.length).toBe(2);
    expect(JSON.stringify(audits)).not.toMatch(/password"|SEALED/i);
  });
});

describe("databases API: nothing sealed in any response", () => {
  it("no sealed column, key id, password or url field, and no secret bytes", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const d = await insertDb(s.project.id, { sealed: true, slug: "secure" });
    await db()
      .insert(databaseLinks)
      .values({ databaseId: d.id, appId: app.id, projectId: s.project.id, envKey: "DATABASE_URL" });
    const bodies: string[] = [];
    const get = await request(s.owner, "GET", s.url);
    bodies.push(JSON.stringify(get.json));
    bodies.push(JSON.stringify((await request(s.owner, "GET", `${s.url}/options`)).json));
    bodies.push(
      JSON.stringify((await request(s.owner, "PUT", `${s.url}/secure/links/${app.slug}`, {})).json),
    );
    bodies.push(JSON.stringify((await request(s.owner, "POST", `${s.url}/secure/restart`)).json));
    await db().update(databases).set({ status: "error" }).where(eq(databases.id, d.id));
    bodies.push(JSON.stringify((await request(s.owner, "POST", `${s.url}/secure/retry`)).json));
    bodies.push(
      JSON.stringify((await request(s.owner, "POST", `${s.url}/secure/redeploy-linked`)).json),
    );
    bodies.push(JSON.stringify((await create(s.owner, s)).json));
    // an error response too
    bodies.push(
      JSON.stringify((await request(s.owner, "DELETE", `${s.url}/secure`, { confirm: "x" })).json),
    );
    expect((get.json.databases as unknown[]).length).toBe(1);

    const forbidden = /sealed|key_?id|password|secret|url$|"url"|dsn|connection/i;
    const keysOf = (v: unknown): string[] =>
      v && typeof v === "object" ? Object.entries(v).flatMap(([k, x]) => [k, ...keysOf(x)]) : [];
    for (const b of bodies) {
      for (const k of keysOf(JSON.parse(b))) {
        // envKey (the variable name, e.g. DATABASE_URL, is a value, not a key) is allowed
        expect(k, `key ${k}`).not.toMatch(forbidden);
      }
      expect(b).not.toContain("SEALED-SECRET");
      expect(b).not.toContain("key-SECRET-ID");
      expect(b).not.toContain("registry/img");
      expect(b).not.toMatch(/postgres(ql)?:\/\//);
    }
  });
});

describe("project delete guard", () => {
  const del = (u: TestUser, p: { slug: string }) =>
    request(u, "DELETE", `/api/projects/${p.slug}`, { confirm: p.slug });

  it("empty project: deleted", async () => {
    const s = await setup();
    const r = await del(s.owner, s.project);
    expect(r.status).toBe(200);
    const left = await db()
      .select({ id: projects.id })
      .from(projects)
      .where(eq(projects.id, s.project.id));
    expect(left).toHaveLength(0);
  });

  it("apps only: 409 with the slugs, nothing deleted, no audit row", async () => {
    const s = await setup();
    const a = await makeApp(s.project.id);
    const r = await del(s.owner, s.project);
    expect(r.status).toBe(409);
    expect(r.json).toEqual({ error: "has_apps_or_databases", apps: [a.slug], databases: [] });
    const left = await db()
      .select({ id: projects.id })
      .from(projects)
      .where(eq(projects.id, s.project.id));
    expect(left).toHaveLength(1);
    const audits = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.action, "project.deleted"), eq(auditLog.target, s.project.slug)));
    expect(audits).toHaveLength(0);
    // an app that is being deleted still counts until the agent finishes
    await db().update(apps).set({ status: "deleting" }).where(eq(apps.id, a.id));
    expect((await del(s.owner, s.project)).status).toBe(409);
  });

  it("databases only: 409 with the names", async () => {
    const s = await setup();
    const d = await insertDb(s.project.id, { slug: "main" });
    const r = await del(s.owner, s.project);
    expect(r.status).toBe(409);
    expect(r.json).toEqual({ error: "has_apps_or_databases", apps: [], databases: [d.slug] });
    // still refused while the database is being deleted
    await db().update(databases).set({ status: "deleting" }).where(eq(databases.id, d.id));
    expect((await del(s.owner, s.project)).status).toBe(409);
    // gone once the agent removed the row
    await db().delete(databases).where(eq(databases.id, d.id));
    expect((await del(s.owner, s.project)).status).toBe(200);
  });

  it("both: lists both; only owners can try", async () => {
    const s = await setup();
    const a = await makeApp(s.project.id);
    const d = await insertDb(s.project.id);
    const r = await del(s.owner, s.project);
    expect(r.json).toEqual({ error: "has_apps_or_databases", apps: [a.slug], databases: [d.slug] });
    expect((await del(s.admin, s.project)).status).toBe(403);
  });

  it("the foreign key refuses a raw delete of a project with databases", async () => {
    const s = await setup();
    await insertDb(s.project.id);
    await expect(db().delete(projects).where(eq(projects.id, s.project.id))).rejects.toThrow();
  });

  it("a create in flight is counted: the delete waits for it and answers 409", async () => {
    const s = await setup();
    let release: () => void = () => {};
    const hold = new Promise<void>((r) => {
      release = r;
    });
    let inserted: () => void = () => {};
    const ready = new Promise<void>((r) => {
      inserted = r;
    });
    // An uncommitted database insert (it holds a lock on the project row).
    const pending = db().transaction(async (tx) => {
      await tx.insert(databases).values({
        projectId: s.project.id,
        slug: "racing",
        kind: "redis",
        version: "7",
        memoryMb: 64,
        cpuMillis: 100,
        diskQuotaMb: 128,
      });
      inserted();
      await hold;
    });
    await ready;
    let settled = false;
    const deleting = del(s.owner, s.project).then((r) => {
      settled = true;
      return r;
    });
    await new Promise((r) => setTimeout(r, 400));
    expect(settled).toBe(false); // waiting on the lock, not racing past it
    release();
    await pending;
    const r = await deleting;
    expect(r.status).toBe(409);
    expect(r.json.databases).toEqual(["racing"]);
  });

  it("a create that loses to the delete finds the project gone (404)", async () => {
    const s = await setup();
    let release: () => void = () => {};
    const hold = new Promise<void>((r) => {
      release = r;
    });
    let locked: () => void = () => {};
    const ready = new Promise<void>((r) => {
      locked = r;
    });
    // Hold the project row the way the delete does.
    const holder = db().transaction(async (tx) => {
      await tx
        .select({ id: projects.id })
        .from(projects)
        .where(eq(projects.id, s.project.id))
        .for("update");
      locked();
      await hold;
      await tx.delete(projects).where(eq(projects.id, s.project.id));
    });
    await ready;
    const creating = create(s.owner, s, { name: "late", kind: "redis", version: "7" });
    await new Promise((r) => setTimeout(r, 300));
    release();
    await holder;
    const r = await creating;
    expect(r.status).toBe(404);
    const left = await db()
      .select({ id: databases.id })
      .from(databases)
      .where(eq(databases.projectId, s.project.id));
    expect(left).toHaveLength(0);
  });
});

// A delete takes a final backup first when the project has a usable
// target. The panel only reports it and queues the job; the agent decides again.
describe("databases API: final backup on delete", () => {
  const target = (
    projectId: string,
    over: Partial<typeof projectBackupTargets.$inferInsert> = {},
  ) =>
    db()
      .insert(projectBackupTargets)
      .values({
        projectId,
        endpoint: "https://abc123.r2.cloudflarestorage.com",
        bucket: "my-backups",
        prefix: "modulo/",
        sealedCredentials: Buffer.alloc(64, 1),
        keyId: "k1",
        ageRecipient: `age1${"q".repeat(58)}`,
        recipientFingerprint: "0123456789ab",
        enabled: true,
        testOk: true,
        testedAt: new Date(),
        ...over,
      });
  const redisOf = (kind: "postgres" | "redis") =>
    kind === "redis"
      ? { sealed: true, kind, version: "7", sealedAdminPassword: Buffer.from("SEALED-ADMIN") }
      : { sealed: true, kind };
  const deleteJob = async (databaseId: string) => {
    const j = (await jobsFor(databaseId)).filter((x) => x.type === "database_delete");
    expect(j).toHaveLength(1);
    return j[0];
  };
  const auditOf = async (projectId: string) =>
    (
      await db()
        .select({ a: auditLog.action, m: auditLog.metadata })
        .from(auditLog)
        .where(eq(auditLog.projectId, projectId))
    ).filter((r) => r.a === "database.deleted");

  it("with a tested target: the list says so, the delete says so, the job carries no skip", async () => {
    const s = await setup();
    const d = await insertDb(s.project.id, { sealed: true });
    await target(s.project.id);
    const list = await request(s.owner, "GET", s.url);
    expect((list.json.databases as { finalBackup: boolean }[])[0]?.finalBackup).toBe(true);
    const r = await request(s.owner, "DELETE", `${s.url}/${d.slug}`, { confirm: d.slug });
    expect(r.status).toBe(202);
    expect(r.json.finalBackup).toBe("required");
    expect((await deleteJob(d.id))?.payload).toEqual({ database_id: d.id });
    const a = await auditOf(s.project.id);
    expect(a[0]?.m).toMatchObject({ final_backup: "required" });
  });

  it("without a target, with a disabled or untested one, or Redis without include_redis: none", async () => {
    const s = await setup();
    const check = async (kind: "postgres" | "redis") => {
      const d = await insertDb(s.project.id, redisOf(kind));
      const r = await request(s.owner, "DELETE", `${s.url}/${d.slug}`, { confirm: d.slug });
      expect(r.status).toBe(202);
      expect(r.json.finalBackup).toBe("none");
      return d;
    };
    await check("postgres"); // no target
    await db().delete(databases).where(eq(databases.projectId, s.project.id));
    await target(s.project.id, { enabled: false });
    await check("postgres");
    await db().delete(databases).where(eq(databases.projectId, s.project.id));
    await db()
      .update(projectBackupTargets)
      .set({ enabled: true, testOk: null, testedAt: null })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    await check("postgres");
    await db().delete(databases).where(eq(databases.projectId, s.project.id));
    await db()
      .update(projectBackupTargets)
      .set({ testOk: true, testedAt: new Date(), includeRedis: false })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    await check("redis");
    const list = await request(s.owner, "GET", s.url);
    expect((list.json.databases as { finalBackup: boolean }[]).map((x) => x.finalBackup)).toEqual([
      false,
    ]);
    await db().delete(databases).where(eq(databases.projectId, s.project.id));
    await db()
      .update(projectBackupTargets)
      .set({ includeRedis: true })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    const red = await insertDb(s.project.id, redisOf("redis"));
    const r = await request(s.owner, "DELETE", `${s.url}/${red.slug}`, { confirm: red.slug });
    expect(r.json.finalBackup).toBe("required");
  });

  it("skip needs the typed words, only matters with a target, and is audited", async () => {
    const s = await setup();
    await target(s.project.id);
    const d = await insertDb(s.project.id, { sealed: true });
    const url = `${s.url}/${d.slug}`;
    const skip = (extra: Record<string, unknown>) =>
      request(s.owner, "DELETE", url, { confirm: d.slug, finalBackup: "skip", ...extra });
    expect((await skip({})).status).toBe(400); // no second word
    expect((await skip({ confirmSkip: "No Backup" })).status).toBe(400);
    expect((await skip({ confirmSkip: "no backup" })).status).toBe(202);
    const job = await deleteJob(d.id);
    expect(job?.payload).toEqual({ database_id: d.id, final_backup: "skip" });
    expect((await auditOf(s.project.id))[0]?.m).toMatchObject({ final_backup: "skipped" });
    // the row is not blocked any more once a delete is queued again
    const [row] = await db().select().from(databases).where(eq(databases.id, d.id));
    expect(row?.status).toBe("deleting");
  });

  it("a queued delete clears an old blocked code; a developer or admin cannot delete or skip", async () => {
    const s = await setup();
    await target(s.project.id);
    const d = await insertDb(s.project.id, {
      sealed: true,
      deleteBlockedCode: "endpoint_unreachable",
    });
    const url = `${s.url}/${d.slug}`;
    const list = await request(s.owner, "GET", s.url);
    expect((list.json.databases as { deleteBlockedCode: string }[])[0]?.deleteBlockedCode).toBe(
      "endpoint_unreachable",
    );
    const body = { confirm: d.slug, finalBackup: "skip", confirmSkip: "no backup" };
    expect((await request(s.dev, "DELETE", url, body)).status).toBe(403);
    expect((await request(s.admin, "DELETE", url, body)).status).toBe(403); // backup.manage, but not database.delete
    expect((await request(s.viewer, "DELETE", url, body)).status).toBe(403);
    expect((await request(s.outsider, "DELETE", url, body)).status).toBe(404);
    expect((await jobsFor(d.id)).filter((j) => j.type === "database_delete")).toHaveLength(0);
    expect((await request(s.owner, "DELETE", url, { confirm: d.slug })).status).toBe(202);
    const [row] = await db().select().from(databases).where(eq(databases.id, d.id));
    expect(row?.deleteBlockedCode).toBeNull();
  });
});

describe("databases API: name families and rename", () => {
  it("a new database gets Modulo names and roles by default, configured ones when set", async () => {
    const s = await setup();
    const a = await create(s.dev, s);
    expect(a.status).toBe(201);
    const [rowA] = await db()
      .select()
      .from(databases)
      .where(eq(databases.id, a.json.id as string));
    expect(rowA?.containerName).toMatch(/^modulo-db-[0-9a-f]{8}$/);
    expect(rowA?.volumeName).toMatch(/^modulo-dbdata-[0-9a-f]{8}$/);
    expect(rowA?.rolePrefix).toBe("modulo");

    process.env.DATABASE_NAME_PREFIX = "acme";
    process.env.DATABASE_ROLE_PREFIX = "acme";
    try {
      const b = await create(s.dev, s);
      expect(b.status).toBe(201);
      const [rowB] = await db()
        .select()
        .from(databases)
        .where(eq(databases.id, b.json.id as string));
      expect(rowB?.containerName).toMatch(/^acme-db-[0-9a-f]{8}$/);
      expect(rowB?.volumeName).toMatch(/^acme-dbdata-[0-9a-f]{8}$/);
      expect(rowB?.rolePrefix).toBe("acme");
    } finally {
      delete process.env.DATABASE_NAME_PREFIX;
      delete process.env.DATABASE_ROLE_PREFIX;
    }
  });
});
