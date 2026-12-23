import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  bucketLinks,
  buckets,
  builds,
  configSources,
  db,
  deployments,
  envVars,
  githubInstallations,
  githubRepos,
  jobs,
  projects,
} from "@server/db";
import { and, eq, inArray, sql } from "drizzle-orm";
import { afterEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request, type TestUser, tag } from "./helpers";

// The crate lifecycle API. The panel only inserts rows; the fake agent
// here is the test itself (it flips statuses and writes sealed columns directly).

const rid = () => randomInt(1_000_000, 2_000_000_000);
const projectIds: string[] = [];

// The platform limits are global, so every test removes what it made.
afterEach(async () => {
  if (projectIds.length) {
    await db().delete(buckets).where(inArray(buckets.projectId, projectIds));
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
    url: `/api/projects/${project.slug}/crates`,
  };
}
type Setup = Awaited<ReturnType<typeof setup>>;

const name = () => `cr-${tag()}`;
// A small quota keeps the 25 GB platform budget free for the tests running beside this one.
const create = (u: TestUser | null, s: Setup, body: Record<string, unknown> = {}) =>
  request(u, "POST", s.url, { name: name(), quotaMb: 100, ...body });

const SEALED = Buffer.from("SEALED-BROWSE-SECRET-BYTES");
const GARAGE_ID = "GKdeadbeefdeadbeefdeadbeef";
const KEY_ID = "agent-key-SECRET-ID";

// A crate as the agent leaves it (any status), for states the API cannot reach.
async function insertCrate(
  projectId: string,
  o: Partial<typeof buckets.$inferInsert> & { ready?: boolean } = {},
) {
  const { ready, ...rest } = o;
  const [row] = await db()
    .insert(buckets)
    .values({
      projectId,
      slug: name(),
      quotaMb: 100,
      ...(ready
        ? {
            status: "ready",
            sealedBrowseSecret: SEALED,
            keyId: KEY_ID,
            garageKeyId: GARAGE_ID,
            bytesUsed: 1000,
            objectsUsed: 3,
          }
        : {}),
      ...rest,
    })
    .returning({ id: buckets.id, slug: buckets.slug, s3Name: buckets.s3Name });
  return row as { id: string; slug: string; s3Name: string };
}

const jobsFor = (key: "crate_id" | "link_id", id: string) =>
  db().select().from(jobs).where(sql`${jobs.payload}->>${key} = ${id}`);

const auditFor = (projectId: string, action: string) =>
  db()
    .select()
    .from(auditLog)
    .where(and(eq(auditLog.projectId, projectId), eq(auditLog.action, action)));

// What the agent does once a link job has run: key sealed, row ready.
async function readyLink(linkId: string) {
  await db()
    .update(bucketLinks)
    .set({
      status: "ready",
      garageKeyId: "GK0123456789abcdef01234567",
      sealedSecret: Buffer.from("SEALED-LINK-SECRET"),
      keyId: KEY_ID,
      updatedAt: new Date(),
    })
    .where(eq(bucketLinks.id, linkId));
}

// Every key in a JSON value, to look for anything a secret could hide under.
function keysOf(v: unknown, out: string[] = []): string[] {
  if (Array.isArray(v)) for (const x of v) keysOf(x, out);
  else if (v && typeof v === "object") {
    for (const [k, x] of Object.entries(v)) {
      out.push(k);
      keysOf(x, out);
    }
  }
  return out;
}
const FORBIDDEN = /sealed|secret|garage_?key|key_?id|password|token|presign|^url$/i;

describe("crates API: roles", () => {
  it("viewer sees; developer creates and links; admin rotates and sets a quota; owner deletes", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const made = await create(s.dev, s, { name: "main" });
    expect(made.status).toBe(201);
    expect(made.json.status).toBe("creating");
    expect(made.json.name).toBe("main");
    expect(made.json.quotaMb).toBe(100);
    const base = `${s.url}/main`;
    // The job the agent picks up, and nothing else in its payload.
    const q = await jobsFor("crate_id", made.json.id as string);
    expect(q).toHaveLength(1);
    expect(q[0]?.type).toBe("crate_create");
    expect(q[0]?.requestedBy).toBe(s.dev.id);
    expect(q[0]?.projectId).toBe(s.project.id);
    expect(q[0]?.payload).toEqual({ crate_id: made.json.id });
    expect(await auditFor(s.project.id, "crate.created")).toHaveLength(1);

    // viewer: reads, nothing else
    expect((await request(s.viewer, "GET", s.url)).status).toBe(200);
    expect((await request(s.viewer, "GET", `${s.url}/options`)).status).toBe(200);
    expect((await request(s.viewer, "GET", base)).status).toBe(200);
    expect((await create(s.viewer, s)).status).toBe(403);
    for (const [m, p, b] of [
      ["POST", `${base}/retry`],
      ["PATCH", `${base}/quota`, { quotaMb: 200 }],
      ["POST", `${base}/redeploy-linked`],
      ["PUT", `${base}/links/${app.slug}`, {}],
      ["DELETE", `${base}/links/${app.slug}`],
      ["POST", `${base}/links/${app.slug}/rotate`],
      ["DELETE", base, { confirm: "main" }],
    ] as const) {
      expect((await request(s.viewer, m, p, b)).status, `viewer ${m} ${p}`).toBe(403);
    }
    // an outsider cannot tell the crate exists
    for (const [m, p, b] of [
      ["GET", base],
      ["GET", s.url],
      ["POST", s.url, { name: name() }],
      ["DELETE", base, { confirm: "main" }],
    ] as const) {
      expect((await request(s.outsider, m, p, b)).status, `outsider ${m} ${p}`).toBe(404);
    }
    expect((await request(null, "GET", s.url)).status).toBe(401);

    // developer: quota, rotate and delete are not theirs; link is
    const live = await insertCrate(s.project.id, { ready: true });
    const lbase = `${s.url}/${live.slug}`;
    expect((await request(s.dev, "PUT", `${lbase}/links/${app.slug}`, {})).status).toBe(200);
    expect((await request(s.dev, "PATCH", `${lbase}/quota`, { quotaMb: 200 })).status).toBe(403);
    expect((await request(s.dev, "POST", `${lbase}/links/${app.slug}/rotate`)).status).toBe(403);
    expect((await request(s.dev, "DELETE", lbase, { confirm: live.slug })).status).toBe(403);
    expect((await request(s.dev, "POST", `${lbase}/redeploy-linked`)).status).toBe(202);
    expect((await request(s.dev, "DELETE", `${lbase}/links/${app.slug}`)).status).toBe(202);

    // admin: quota and rotate yes, delete no (owner)
    expect((await request(s.admin, "PATCH", `${lbase}/quota`, { quotaMb: 200 })).status).toBe(200);
    expect((await request(s.admin, "DELETE", lbase, { confirm: live.slug })).status).toBe(403);
    expect((await request(s.admin, "GET", s.url)).status).toBe(200);

    // owner and platform admin delete
    expect((await request(s.owner, "DELETE", lbase, { confirm: live.slug })).status).toBe(202);
    const other = await insertCrate(s.project.id, { ready: true });
    expect(
      (await request(s.platformAdmin, "DELETE", `${s.url}/${other.slug}`, { confirm: other.slug }))
        .status,
    ).toBe(202);
  });

  it("checks can() before validating: a viewer or an outsider with a junk body gets 403 or 404", async () => {
    const s = await setup();
    expect((await request(s.viewer, "POST", s.url, { name: "BAD NAME" })).status).toBe(403);
    expect((await request(s.outsider, "POST", s.url, { name: "BAD NAME" })).status).toBe(404);
    expect((await request(s.dev, "POST", s.url, { name: "BAD NAME" })).status).toBe(400);
  });
});

describe("crates API: responses carry no secret", () => {
  it("returns names, status, sizes and the non-secret connection values, never a key", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const l = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {});
    const link = await db().select().from(bucketLinks).where(eq(bucketLinks.appId, app.id));
    await readyLink(link[0]?.id as string);
    await db()
      .update(bucketLinks)
      .set({ retiringKeyId: "GKoldoldoldoldoldoldold01" })
      .where(eq(bucketLinks.appId, app.id));

    const responses = [
      await request(s.viewer, "GET", s.url),
      await request(s.viewer, "GET", `${s.url}/options`),
      await request(s.viewer, "GET", `${s.url}/${c.slug}`),
      l,
      await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {}),
      await request(s.admin, "PATCH", `${s.url}/${c.slug}/quota`, { quotaMb: 300 }),
    ];
    for (const r of responses) {
      expect(r.status).toBe(200);
      const text = JSON.stringify(r.json);
      for (const secret of [SEALED.toString(), GARAGE_ID, KEY_ID, "SEALED-LINK-SECRET"]) {
        expect(text).not.toContain(secret);
      }
      expect(text).not.toContain("GKoldold");
      expect(keysOf(r.json).filter((k) => FORBIDDEN.test(k))).toEqual([]);
    }
    const one = responses[2]?.json as Record<string, unknown>;
    expect(one.connect).toEqual({
      endpoint: "https://s3.platform.test",
      region: "garage",
      bucket: c.s3Name,
      forcePathStyle: true,
      defaultPrefix: "S3_",
    });
    const links = one.links as Array<Record<string, unknown>>;
    expect(links[0]).toMatchObject({
      app: app.slug,
      envPrefix: "S3_",
      status: "ready",
      rotating: true,
    });
    expect(links[0]?.envNames).toEqual([
      "S3_ENDPOINT",
      "S3_REGION",
      "S3_BUCKET",
      "S3_ACCESS_KEY_ID",
      "S3_SECRET_ACCESS_KEY",
      "S3_FORCE_PATH_STYLE",
    ]);
  });

  it("keeps secrets out of the audit log and the job payloads too", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {});
    const rows = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    const js = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    const text = JSON.stringify([rows, js]);
    for (const secret of [SEALED.toString(), GARAGE_ID, KEY_ID]) {
      expect(text).not.toContain(secret);
    }
  });
});

describe("crates API: create, retry, quota, delete", () => {
  it("validates the name and the quota, refuses a name twice, and enforces the limits", async () => {
    const s = await setup();
    for (const bad of ["Upper", "a--b", "modulo-x", "9lives", "", "x".repeat(31)]) {
      expect((await create(s.dev, s, { name: bad })).status, bad).toBe(400);
    }
    expect((await create(s.dev, s, { quotaMb: 99 })).status).toBe(400);
    expect((await create(s.dev, s, { quotaMb: 10241 })).status).toBe(400);
    expect((await create(s.dev, s, { quotaMb: 1.5 })).status).toBe(400);
    const first = await create(s.dev, s, { name: "files" });
    expect(first.status).toBe(201);
    const dup = await create(s.dev, s, { name: "files" });
    expect(dup.status).toBe(409);
    expect(dup.json.error).toBe("name_in_use");
    // the default quota is 5 GB
    const dflt = await request(s.dev, "POST", s.url, { name: "dflt" });
    expect(dflt.json.quotaMb).toBe(5120);
    // 5 per project: three more fill it, the sixth is refused
    for (let i = 0; i < 3; i++) expect((await create(s.dev, s)).status).toBe(201);
    const sixth = await create(s.dev, s);
    expect(sixth.status).toBe(409);
    expect(sixth.json.error).toBe("project_limit");
    expect(typeof sixth.json.message).toBe("string");
  });

  it("retries only a crate in error, and sets creating again", async () => {
    const s = await setup();
    const c = await insertCrate(s.project.id, { status: "error", error: "garage_unavailable" });
    const r = await request(s.dev, "POST", `${s.url}/${c.slug}/retry`);
    expect(r.status).toBe(200);
    expect(r.json.status).toBe("creating");
    expect(r.json.error).toBeNull();
    expect((await jobsFor("crate_id", c.id)).map((j) => j.type)).toEqual(["crate_create"]);
    expect((await request(s.dev, "POST", `${s.url}/${c.slug}/retry`)).status).toBe(409);
  });

  it("changes the quota for an admin only, on a ready crate, never below what is stored", async () => {
    const s = await setup();
    const c = await insertCrate(s.project.id, { ready: true, bytesUsed: 150 * 1024 * 1024 });
    const url = `${s.url}/${c.slug}/quota`;
    expect((await request(s.admin, "PATCH", url, { quotaMb: 100 })).json.error).toBe("below_usage");
    expect((await request(s.admin, "PATCH", url, { quotaMb: 50 })).status).toBe(400);
    const ok = await request(s.admin, "PATCH", url, { quotaMb: 200 });
    expect(ok.status).toBe(200);
    expect(ok.json.quotaMb).toBe(200);
    const [row] = await db().select().from(buckets).where(eq(buckets.id, c.id));
    expect(row?.quotaMb).toBe(200);
    expect(await auditFor(s.project.id, "crate.quota_changed")).toHaveLength(1);
    // the agent is asked to apply it (a system job: no requester)
    const sys = await db().select().from(jobs).where(eq(jobs.type, "crate_reconcile"));
    expect(sys.some((j) => j.requestedBy === null)).toBe(true);
    const creating = await insertCrate(s.project.id);
    expect(
      (await request(s.admin, "PATCH", `${s.url}/${creating.slug}/quota`, { quotaMb: 200 })).json
        .error,
    ).toBe("not_ready");
  });

  it("refuses a quota over the platform budget", async () => {
    const s = await setup();
    const c = await insertCrate(s.project.id, { ready: true });
    // Fill the budget with two crates owned by throwaway projects (cleaned in afterEach).
    const owner = await makeUser();
    const p = await makeProject([[owner, "owner"]]);
    projectIds.push(p.id);
    const [{ total } = { total: 0 }] = await db()
      .select({ total: sql<number>`coalesce(sum(${buckets.quotaMb}), 0)::int` })
      .from(buckets);
    // Leave 100 MB of budget: raising a 100 MB crate to 300 MB needs 200 more.
    let fill = 25600 - total - 100;
    for (let i = 0; fill > 0; i++) {
      const part = Math.min(fill, 10240);
      await db()
        .insert(buckets)
        .values({ projectId: p.id, slug: `fill${i}`, quotaMb: part });
      fill -= part;
    }
    const r = await request(s.admin, "PATCH", `${s.url}/${c.slug}/quota`, { quotaMb: 300 });
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("storage_budget");
  });

  it("deletes with the typed name: status deleting, links revoking, one job, audited", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {});
    const url = `${s.url}/${c.slug}`;
    expect((await request(s.owner, "DELETE", url, { confirm: "wrong" })).json.error).toBe(
      "slug_mismatch",
    );
    expect((await request(s.owner, "DELETE", url, {})).status).toBe(400);
    // a typed name never reveals whether a crate exists
    expect((await request(s.owner, "DELETE", `${s.url}/nope`, { confirm: "wrong" })).status).toBe(
      404,
    );
    const r = await request(s.owner, "DELETE", url, { confirm: c.slug });
    expect(r.status).toBe(202);
    const [row] = await db().select().from(buckets).where(eq(buckets.id, c.id));
    expect(row?.status).toBe("deleting");
    const [link] = await db().select().from(bucketLinks).where(eq(bucketLinks.bucketId, c.id));
    expect(link?.status).toBe("revoking");
    const q = (await jobsFor("crate_id", c.id)).filter((j) => j.type === "crate_delete");
    expect(q).toHaveLength(1);
    expect(q[0]?.requestedBy).toBe(s.owner.id);
    const [a] = await auditFor(s.project.id, "crate.deleted");
    expect(a?.metadata).toEqual({ links: 1 });
    // a link on a deleting crate is refused
    const app2 = await makeApp(s.project.id);
    expect((await request(s.dev, "PUT", `${url}/links/${app2.slug}`, {})).json.error).toBe(
      "deleting",
    );
  });

  it("another project's crate is 404, never reachable through your own project", async () => {
    const s = await setup();
    const t = await setup();
    const theirs = await insertCrate(t.project.id, { ready: true });
    for (const [m, b] of [
      ["GET", undefined],
      ["PATCH", { quotaMb: 200 }],
      ["DELETE", { confirm: theirs.slug }],
      ["POST", undefined],
    ] as const) {
      const path =
        m === "PATCH"
          ? `${s.url}/${theirs.slug}/quota`
          : m === "POST"
            ? `${s.url}/${theirs.slug}/retry`
            : `${s.url}/${theirs.slug}`;
      expect((await request(s.owner, m, path, b)).status, `${m} ${path}`).toBe(404);
    }
    expect((await request(s.owner, "GET", s.url)).json.crates).toEqual([]);
  });
});

describe("crates API: links", () => {
  it("links an app: pending row, one crate_link job, audit, default prefix S3_", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const r = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {});
    expect(r.status).toBe(200);
    expect(r.json).toMatchObject({ app: app.slug, envPrefix: "S3_", status: "pending" });
    const [link] = await db().select().from(bucketLinks).where(eq(bucketLinks.bucketId, c.id));
    expect(link?.createdBy).toBe(s.dev.id);
    expect(link?.sealedSecret).toBeNull();
    const q = await jobsFor("link_id", link?.id as string);
    expect(q.map((j) => j.type)).toEqual(["crate_link"]);
    expect(q[0]?.payload).toEqual({ link_id: link?.id });
    expect((await auditFor(s.project.id, "crate.linked"))[0]?.metadata).toMatchObject({
      app: app.slug,
      envPrefix: "S3_",
    });
    // Linking again with the same prefix changes nothing and queues nothing.
    expect((await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {})).status).toBe(
      200,
    );
    expect(await jobsFor("link_id", link?.id as string)).toHaveLength(1);
  });

  it("lists the names a link sets in the app's environment, and never a value", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const put = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {
      envPrefix: "UP_S3_",
    });
    expect(put.status).toBe(200);
    const env = await request(
      s.viewer,
      "GET",
      `/api/projects/${s.project.slug}/apps/${app.slug}/env`,
    );
    expect(env.status).toBe(200);
    expect(env.json.crateLinks).toEqual([
      {
        crate: c.slug,
        envPrefix: "UP_S3_",
        status: "pending",
        keys: [
          "UP_S3_ENDPOINT",
          "UP_S3_REGION",
          "UP_S3_BUCKET",
          "UP_S3_ACCESS_KEY_ID",
          "UP_S3_SECRET_ACCESS_KEY",
          "UP_S3_FORCE_PATH_STYLE",
        ],
      },
    ]);
    // another project's member sees nothing of it
    expect(
      (await request(s.outsider, "GET", `/api/projects/${s.project.slug}/apps/${app.slug}/env`))
        .status,
    ).toBeGreaterThanOrEqual(403);
  });

  it("refuses an app of another project, with no row and no job", async () => {
    const s = await setup();
    const t = await setup();
    const mine = await insertCrate(s.project.id, { ready: true });
    const theirApp = await makeApp(t.project.id);
    const r = await request(s.dev, "PUT", `${s.url}/${mine.slug}/links/${theirApp.slug}`, {});
    expect(r.status).toBe(404);
    expect(await db().select().from(bucketLinks).where(eq(bucketLinks.bucketId, mine.id))).toEqual(
      [],
    );
    // the database says no as well, whatever the route does (composite foreign key)
    await expect(
      db().insert(bucketLinks).values({
        bucketId: mine.id,
        appId: theirApp.id,
        projectId: s.project.id,
      }),
    ).rejects.toThrow();
    // and a crate of another project cannot be reached from my app
    const myApp = await makeApp(s.project.id);
    const theirs = await insertCrate(t.project.id, { ready: true });
    expect(
      (await request(s.dev, "PUT", `${s.url}/${theirs.slug}/links/${myApp.slug}`, {})).status,
    ).toBe(404);
  });

  it("needs a ready crate and a live app, and honours a file that owns crates", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const creating = await insertCrate(s.project.id);
    expect(
      (await request(s.dev, "PUT", `${s.url}/${creating.slug}/links/${app.slug}`, {})).json.error,
    ).toBe("not_ready");
    const c = await insertCrate(s.project.id, { ready: true });
    expect((await request(s.dev, "PUT", `${s.url}/${c.slug}/links/nope`, {})).status).toBe(404);
    const owned = await makeApp(s.project.id, `own-${tag()}`);
    const [o] = await db().select({ repoId: apps.repoId }).from(apps).where(eq(apps.id, owned.id));
    const [src] = await db()
      .insert(configSources)
      .values({ projectId: s.project.id, repoId: o?.repoId as number, branch: "main" })
      .returning({ id: configSources.id });
    await db()
      .update(apps)
      .set({ configSourceId: src?.id, managedFields: ["crates"] })
      .where(eq(apps.id, owned.id));
    const m = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${owned.slug}`, {});
    expect(m.status).toBe(409);
    expect(m.json.error).toBe("managed_by_file");
    expect(m.json.fields).toEqual(["crates"]);
  });

  it("on a managed app an admin can unlink (with a note), a developer cannot, and nobody can link", async () => {
    const s = await setup();
    const c = await insertCrate(s.project.id, { ready: true });
    const owned = await makeApp(s.project.id, `own-${tag()}`);
    const [o] = await db().select({ repoId: apps.repoId }).from(apps).where(eq(apps.id, owned.id));
    const [src] = await db()
      .insert(configSources)
      .values({ projectId: s.project.id, repoId: o?.repoId as number, branch: "main" })
      .returning({ id: configSources.id });
    await db()
      .update(apps)
      .set({ configSourceId: src?.id, managedFields: ["crates"] })
      .where(eq(apps.id, owned.id));
    const [link] = await db()
      .insert(bucketLinks)
      .values({ bucketId: c.id, appId: owned.id, projectId: s.project.id })
      .returning({ id: bucketLinks.id });
    const url = `${s.url}/${c.slug}/links/${owned.slug}`;
    // linking stays refused, for an admin too
    const l = await request(s.admin, "PUT", url, {});
    expect(l.status).toBe(409);
    expect(l.json.error).toBe("managed_by_file");
    // a developer may not revoke
    const d = await request(s.dev, "DELETE", url);
    expect(d.status).toBe(409);
    expect(d.json.error).toBe("managed_by_file");
    // an admin may, and is told the file can link it again
    const a = await request(s.admin, "DELETE", url);
    expect(a.status).toBe(202);
    expect(String(a.json.note)).toContain("modulo.yml");
    const [after] = await db()
      .select()
      .from(bucketLinks)
      .where(eq(bucketLinks.id, link?.id as string));
    expect(after?.status).toBe("revoking");
    expect((await jobsFor("link_id", link?.id as string)).map((j) => j.type)).toEqual([
      "crate_unlink",
    ]);
  });

  it("gives a second crate of the same app its own prefix, and refuses clashes", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const a = await insertCrate(s.project.id, { ready: true });
    const b = await insertCrate(s.project.id, { ready: true, slug: "uploads" });
    expect((await request(s.dev, "PUT", `${s.url}/${a.slug}/links/${app.slug}`, {})).status).toBe(
      200,
    );
    const second = await request(s.dev, "PUT", `${s.url}/${b.slug}/links/${app.slug}`, {});
    expect(second.status).toBe(200);
    expect(second.json.envPrefix).toBe("UPLOADS_S3_");
    // the same prefix on the same app is refused
    const c = await insertCrate(s.project.id, { ready: true });
    const dup = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {
      envPrefix: "S3_",
    });
    expect(dup.status).toBe(409);
    expect(dup.json.error).toBe("prefix_in_use");
    // reserved and malformed prefixes
    for (const bad of ["s3_", "S3", "MODULO_X_", "1X_", "A".repeat(26) + "_"]) {
      expect(
        (await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, { envPrefix: bad }))
          .status,
        bad,
      ).toBe(400);
    }
    // an env var that already has one of the six names
    const other = await makeApp(s.project.id);
    await db()
      .insert(envVars)
      .values({
        projectId: s.project.id,
        appId: other.id,
        key: "FILES_ENDPOINT",
        sealedValue: Buffer.from("x"),
        keyId: "k",
      });
    const clash = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${other.slug}`, {
      envPrefix: "FILES_",
    });
    expect(clash.status).toBe(409);
    expect(clash.json.error).toBe("env_key_in_use");
  });

  it("changes a ready link's prefix without a new job, and retries a failed one", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const url = `${s.url}/${c.slug}/links/${app.slug}`;
    await request(s.dev, "PUT", url, {});
    const [link] = await db().select().from(bucketLinks).where(eq(bucketLinks.bucketId, c.id));
    await readyLink(link?.id as string);
    const moved = await request(s.dev, "PUT", url, { envPrefix: "FILES_" });
    expect(moved.json).toMatchObject({ envPrefix: "FILES_", status: "ready" });
    expect(await jobsFor("link_id", link?.id as string)).toHaveLength(1);
    await db()
      .update(bucketLinks)
      .set({ status: "failed" })
      .where(eq(bucketLinks.id, link?.id as string));
    const retried = await request(s.dev, "PUT", url, {});
    expect(retried.json.status).toBe("pending");
    expect(await jobsFor("link_id", link?.id as string)).toHaveLength(2);
  });

  it("unlinks: revoking at once, a crate_unlink job, and the next link works after the row is gone", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const url = `${s.url}/${c.slug}/links/${app.slug}`;
    expect((await request(s.dev, "DELETE", url)).status).toBe(404);
    await request(s.dev, "PUT", url, {});
    const [link] = await db().select().from(bucketLinks).where(eq(bucketLinks.bucketId, c.id));
    const r = await request(s.dev, "DELETE", url);
    expect(r.status).toBe(202);
    const [after] = await db()
      .select()
      .from(bucketLinks)
      .where(eq(bucketLinks.id, link?.id as string));
    expect(after?.status).toBe("revoking");
    expect((await jobsFor("link_id", link?.id as string)).map((j) => j.type).sort()).toEqual([
      "crate_link",
      "crate_unlink",
    ]);
    // while revoking, a new link click is refused
    expect((await request(s.dev, "PUT", url, {})).json.error).toBe("revoking");
    expect((await auditFor(s.project.id, "crate.unlinked"))[0]?.target).toBe(c.slug);
  });

  it("limits a project to 20 links", async () => {
    const s = await setup();
    const crates = [] as Awaited<ReturnType<typeof insertCrate>>[];
    for (let i = 0; i < 5; i++) crates.push(await insertCrate(s.project.id, { ready: true }));
    const appsMade = [] as Awaited<ReturnType<typeof makeApp>>[];
    for (let i = 0; i < 5; i++) appsMade.push(await makeApp(s.project.id));
    let n = 0;
    for (const c of crates)
      for (const a of appsMade) {
        const r = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${a.slug}`, {
          envPrefix: `K${n}_`,
        });
        n++;
        if (n <= 20) expect(r.status, `link ${n}`).toBe(200);
        else {
          expect(r.status).toBe(409);
          expect(r.json.error).toBe("link_limit");
          return;
        }
      }
  });
});

describe("crates API: rotation", () => {
  it("is admin only, needs a ready link, and queues once", async () => {
    const s = await setup();
    const app = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const url = `${s.url}/${c.slug}/links/${app.slug}/rotate`;
    await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${app.slug}`, {});
    const [link] = await db().select().from(bucketLinks).where(eq(bucketLinks.bucketId, c.id));
    expect((await request(s.dev, "POST", url)).status).toBe(403);
    expect((await request(s.admin, "POST", url)).json.error).toBe("not_ready"); // still pending
    await readyLink(link?.id as string);
    const r = await request(s.admin, "POST", url);
    expect(r.status).toBe(202);
    expect(r.json).toEqual({ queued: true, app: app.slug });
    const q = (await jobsFor("link_id", link?.id as string)).filter(
      (j) => j.type === "crate_rotate",
    );
    expect(q).toHaveLength(1);
    expect(q[0]?.requestedBy).toBe(s.admin.id);
    expect((await request(s.owner, "POST", url)).json.error).toBe("rotation_in_progress");
    await db()
      .update(jobs)
      .set({ status: "succeeded" })
      .where(eq(jobs.id, q[0]?.id as number));
    expect((await request(s.owner, "POST", url)).status).toBe(202);
    expect((await request(s.admin, "POST", `${s.url}/${c.slug}/links/nope/rotate`)).status).toBe(
      404,
    );
    expect(await auditFor(s.project.id, "crate.key_rotated")).toHaveLength(2);
  });
});

describe("crates API: needs redeploy and redeploy-linked", () => {
  it("flags a changed link on the crate and on the app, and redeploys only live apps", async () => {
    const s = await setup();
    const live = await makeLiveApp(s.project.id);
    const idle = await makeApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    const l1 = await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${live.slug}`, {});
    expect(l1.json.needsRedeploy).toBe(false); // a pending link is not in the container yet
    const [link] = await db().select().from(bucketLinks).where(eq(bucketLinks.appId, live.id));
    await readyLink(link?.id as string);
    await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${idle.slug}`, {});
    const listed = (await request(s.dev, "GET", s.url)).json.crates as {
      links: { app: string; needsRedeploy: boolean }[];
    }[];
    expect(listed[0]?.links.find((l) => l.app === live.slug)?.needsRedeploy).toBe(true);
    expect(listed[0]?.links.find((l) => l.app === idle.slug)?.needsRedeploy).toBe(false);

    // the app's own flag comes from the same timestamp
    const appRes = await request(s.dev, "GET", `/api/projects/${s.project.slug}/apps/${live.slug}`);
    expect(appRes.status).toBe(200);
    expect(JSON.stringify(appRes.json)).toContain('"needsRedeploy":true');
    const idleRes = await request(
      s.dev,
      "GET",
      `/api/projects/${s.project.slug}/apps/${idle.slug}`,
    );
    expect(JSON.stringify(idleRes.json)).toContain('"needsRedeploy":false');

    const r = await request(s.admin, "POST", `${s.url}/${c.slug}/redeploy-linked`);
    expect(r.status).toBe(202);
    expect(r.json.queued).toEqual([live.slug]);
    expect(r.json.skipped).toEqual([{ app: idle.slug, reason: "no_live_deployment" }]);
    const deps = await db()
      .select()
      .from(deployments)
      .where(and(eq(deployments.appId, live.id), eq(deployments.trigger, "redeploy")));
    expect(deps).toHaveLength(1);
    const again = await request(s.admin, "POST", `${s.url}/${c.slug}/redeploy-linked`);
    expect(again.json.skipped).toContainEqual({ app: live.slug, reason: "in_progress" });
  });

  it("a developer without approval only files a change request", async () => {
    const s = await setup();
    const live = await makeLiveApp(s.project.id);
    const c = await insertCrate(s.project.id, { ready: true });
    await request(s.dev, "PUT", `${s.url}/${c.slug}/links/${live.slug}`, {});
    const r = await request(s.dev, "POST", `${s.url}/${c.slug}/redeploy-linked`);
    expect(r.status).toBe(202);
    expect(r.json.queued).toEqual([]);
    expect((r.json.requested as unknown[]).length).toBe(1);
    const deps = await db()
      .select()
      .from(deployments)
      .where(and(eq(deployments.appId, live.id), eq(deployments.trigger, "redeploy")));
    expect(deps).toHaveLength(0);
  });
});

describe("crates: a project with crates cannot be deleted", () => {
  it("is restricted by the foreign key", async () => {
    const s = await setup();
    await insertCrate(s.project.id, { ready: true });
    await expect(db().delete(projects).where(eq(projects.id, s.project.id))).rejects.toThrow();
  });
});
