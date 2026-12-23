import { randomInt } from "node:crypto";
import { api } from "@server/app";
import {
  auditLog,
  buildLogLines,
  builds,
  db,
  githubInstallations,
  githubRepos,
  jobs,
  memberships,
} from "@server/db";
import { logHub, MAX_STREAMS } from "@server/github/log-hub";
import { clearRepoCache } from "@server/github/user-repos";
import { and, eq, sql } from "drizzle-orm";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request, type TestUser } from "./helpers";

// No real token and no real network: the user's GitHub token is a constant
// and api.github.com is a stub.
vi.mock("@server/github/user-token", () => ({ getUserGithubToken: async () => "user-token" }));

const rid = () => randomInt(1_000_000, 2_000_000_000);

type Fake = Record<string, { status?: number; body: unknown; link?: string }>;
function fakeGithub(routes: Fake) {
  const seen: Array<{ url: string; auth: string | null }> = [];
  vi.stubGlobal("fetch", async (input: string | URL, init?: RequestInit) => {
    const url = String(input);
    const auth = new Headers(init?.headers).get("authorization");
    seen.push({ url, auth });
    const hit = routes[url.replace(/[?&]per_page=100/, "").replace("https://api.github.com", "")];
    if (!hit) return new Response("{}", { status: 404 });
    const headers: Record<string, string> = { "content-type": "application/json" };
    if (hit.link) headers.link = hit.link;
    return new Response(JSON.stringify(hit.body), { status: hit.status ?? 200, headers });
  });
  return seen;
}

async function installation(opts: { suspended?: boolean } = {}) {
  const id = rid();
  await db()
    .insert(githubInstallations)
    .values({
      installationId: id,
      accountLogin: `acct-${id}`,
      accountType: "User",
      suspendedAt: opts.suspended ? new Date() : null,
    });
  return id;
}

async function repo(installationId: number, name = `r-${rid()}`) {
  const id = rid();
  await db()
    .insert(githubRepos)
    .values({
      repoId: id,
      installationId,
      fullName: `acct/${name}`,
      private: true,
      defaultBranch: "main",
    });
  return id;
}

const appBody = (repoId: number, slug: string) => ({
  name: "Web",
  slug,
  repoId,
  productionBranch: "main",
});

beforeEach(() => clearRepoCache());
afterEach(() => vi.unstubAllGlobals());

describe("connectable repos", () => {
  it("returns only repos GitHub shows the user and the App is installed on", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "admin"]]);
    const inst = await installation();
    const suspended = await installation({ suspended: true });
    const notKnown = rid(); // GitHub lists it; Modulo has no row
    const shown = await repo(inst, "shown");
    const hidden = await repo(inst, "hidden"); // in github_repos, not shown to this user
    const underSuspended = await repo(suspended, "suspended");
    const seen = fakeGithub({
      "/user/installations": {
        body: { installations: [{ id: inst }, { id: suspended }, { id: notKnown }] },
      },
      [`/user/installations/${inst}/repositories`]: {
        body: { repositories: [{ id: shown }, { id: rid() /* App not installed on it */ }] },
      },
      [`/user/installations/${suspended}/repositories`]: {
        body: { repositories: [{ id: underSuspended }] },
      },
    });

    const res = await request(owner, "GET", `/api/projects/${project.slug}/github/repos`);
    expect(res.status).toBe(200);
    const repos = res.json.repos as Array<{ repoId: number; fullName: string }>;
    expect(repos.map((r) => r.repoId)).toEqual([shown]);
    expect(repos.map((r) => r.repoId)).not.toContain(hidden);
    expect(JSON.stringify(res.json)).not.toContain("user-token");
    // The suspended and unknown installations were never queried.
    expect(seen.some((s) => s.url.includes(`/${suspended}/`))).toBe(false);
    expect(seen.some((s) => s.url.includes(`/${notKnown}/`))).toBe(false);
    expect(seen.every((s) => s.auth === "Bearer user-token")).toBe(true);
  });

  it("uses GitHub's default branch and refreshes the stored placeholder", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "admin"]]);
    const inst = await installation();
    const r = await repo(inst); // stored as "main"
    fakeGithub({
      "/user/installations": { body: { installations: [{ id: inst }] } },
      [`/user/installations/${inst}/repositories`]: {
        body: { repositories: [{ id: r, default_branch: "trunk" }] },
      },
    });
    const res = await request(owner, "GET", `/api/projects/${project.slug}/github/repos`);
    const repos = res.json.repos as Array<{ repoId: number; defaultBranch: string }>;
    expect(repos.find((x) => x.repoId === r)?.defaultBranch).toBe("trunk");
    await vi.waitFor(async () => {
      const [row] = await db().select().from(githubRepos).where(eq(githubRepos.repoId, r));
      expect(row?.defaultBranch).toBe("trunk");
    });
  });

  it("follows pagination on api.github.com only", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "admin"]]);
    const inst = await installation();
    const a = await repo(inst);
    const b = await repo(inst);
    const seen = fakeGithub({
      "/user/installations": { body: { installations: [{ id: inst }] } },
      [`/user/installations/${inst}/repositories`]: {
        body: { repositories: [{ id: a }] },
        link: `<https://api.github.com/page2>; rel="next"`,
      },
      "/page2": {
        body: { repositories: [{ id: b }] },
        link: `<https://evil.example/steal>; rel="next"`,
      },
    });
    const res = await request(owner, "GET", `/api/projects/${project.slug}/github/repos`);
    expect((res.json.repos as Array<{ repoId: number }>).map((r) => r.repoId).sort()).toEqual(
      [a, b].sort(),
    );
    expect(seen.some((s) => s.url.includes("evil.example"))).toBe(false);
  });

  it("is an empty list, not an error, when the App has no repos yet", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "admin"]]);
    fakeGithub({ "/user/installations": { body: { installations: [] } } });
    const res = await request(owner, "GET", `/api/projects/${project.slug}/github/repos`);
    expect(res.status).toBe(200);
    expect(res.json.repos).toEqual([]);
    expect(typeof res.json.installUrl).toBe("string");
  });

  it("asks for a new sign-in when GitHub rejects the token", async () => {
    const owner = await makeUser();
    const project = await makeProject([[owner, "admin"]]);
    fakeGithub({ "/user/installations": { status: 401, body: { message: "Bad credentials" } } });
    const res = await request(owner, "GET", `/api/projects/${project.slug}/github/repos`);
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("reauth_required");
  });

  it("serves the install URL to any signed-in user", async () => {
    const u = await makeUser();
    const res = await request(u, "GET", "/api/github/install-url");
    expect(res.status).toBe(200);
    expect(res.json.url).toBe("https://github.com/apps/test-app/installations/new");
    expect((await request(null, "GET", "/api/github/install-url")).status).toBe(401);
  });
});

describe("apps", () => {
  async function setup() {
    const admin = await makeUser();
    const project = await makeProject([[admin, "admin"]]);
    const inst = await installation();
    const repoId = await repo(inst);
    fakeGithub({
      "/user/installations": { body: { installations: [{ id: inst }] } },
      [`/user/installations/${inst}/repositories`]: { body: { repositories: [{ id: repoId }] } },
    });
    return { admin, project, repoId };
  }

  it("creates an app, audits it, and lists it", async () => {
    const { admin, project, repoId } = await setup();
    const slug = `app-${rid()}`;
    const res = await request(admin, "POST", `/api/projects/${project.slug}/apps`, {
      ...appBody(repoId, slug),
      port: 3000,
      rootDir: "./web/",
    });
    expect(res.status).toBe(201);

    const one = await request(admin, "GET", `/api/projects/${project.slug}/apps/${slug}`);
    expect(one.json).toMatchObject({
      slug,
      port: 3000,
      rootDir: "web",
      cpuMillis: 500,
      memoryMb: 256,
      productionBranch: "main",
    });
    const list = await request(admin, "GET", `/api/projects/${project.slug}/apps`);
    expect((list.json.apps as Array<{ slug: string }>).map((a) => a.slug)).toEqual([slug]);

    const rows = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, project.id), eq(auditLog.action, "app.create")));
    expect(rows).toHaveLength(1);
    expect(rows[0]?.target).toBe(slug);
  });

  it("refuses a slug taken anywhere on the platform, and reserved slugs", async () => {
    const { admin, project, repoId } = await setup();
    const slug = `app-${rid()}`;
    expect(
      (await request(admin, "POST", `/api/projects/${project.slug}/apps`, appBody(repoId, slug)))
        .status,
    ).toBe(201);

    const other = await setup();
    const taken = await request(
      other.admin,
      "POST",
      `/api/projects/${other.project.slug}/apps`,
      appBody(other.repoId, slug),
    );
    expect(taken.status).toBe(409);
    expect(taken.json.error).toBe("slug_taken");

    for (const reserved of ["modulo", "edge", "www", "api", "s3"]) {
      const res = await request(
        admin,
        "POST",
        `/api/projects/${project.slug}/apps`,
        appBody(repoId, reserved),
      );
      expect(res.status, reserved).toBe(400);
    }
  });

  it("refuses a repo the user can't connect, and bad settings", async () => {
    const { admin, project, repoId } = await setup();
    const otherInst = await installation();
    const foreign = await repo(otherInst);
    const path = `/api/projects/${project.slug}/apps`;
    const res = await request(admin, "POST", path, appBody(foreign, `a-${rid()}`));
    expect(res.status).toBe(400);
    expect(res.json.error).toBe("repo_not_available");

    for (const bad of [
      { rootDir: "../etc" },
      { rootDir: "/abs" },
      { port: 0 },
      { cpuMillis: 50 },
      { memoryMb: 99999 },
    ]) {
      const r = await request(admin, "POST", path, { ...appBody(repoId, `a-${rid()}`), ...bad });
      expect(r.status, JSON.stringify(bad)).toBe(400);
    }
  });

  it("updates settings but never the slug", async () => {
    const { admin, project, repoId } = await setup();
    const slug = `app-${rid()}`;
    await request(admin, "POST", `/api/projects/${project.slug}/apps`, appBody(repoId, slug));
    const path = `/api/projects/${project.slug}/apps/${slug}`;
    expect((await request(admin, "PATCH", path, { port: 9000, memoryMb: 512 })).status).toBe(200);
    expect((await request(admin, "PATCH", path, {})).status).toBe(400);
    expect((await request(admin, "PATCH", path, { slug: "other" })).status).toBe(400);
    const one = await request(admin, "GET", path);
    expect(one.json).toMatchObject({ slug, port: 9000, memoryMb: 512 });
    const rows = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, project.id), eq(auditLog.action, "app.update")));
    expect(rows).toHaveLength(1);
  });

  it("updates the release and rollback commands, audits the field names only", async () => {
    const { admin, project, repoId } = await setup();
    const slug = `app-${rid()}`;
    await request(admin, "POST", `/api/projects/${project.slug}/apps`, appBody(repoId, slug));
    const path = `/api/projects/${project.slug}/apps/${slug}`;
    const cmd = "npx prisma migrate deploy";
    const res = await request(admin, "PATCH", path, {
      releaseCommand: `  ${cmd}  `,
      releaseTimeoutSeconds: 300,
      rollbackCommand: "npx knex migrate:down",
    });
    expect(res.status).toBe(200);
    const one = await request(admin, "GET", path);
    expect(one.json).toMatchObject({
      releaseCommand: cmd,
      releaseTimeoutSeconds: 300,
      rollbackCommand: "npx knex migrate:down",
    });
    const rows = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, project.id), eq(auditLog.action, "app.update")));
    const meta = JSON.stringify(rows[0]?.metadata);
    expect(meta).toContain("releaseCommand");
    expect(meta).not.toContain("prisma");
    expect(meta).not.toContain("knex");
    // null clears a command.
    expect((await request(admin, "PATCH", path, { releaseCommand: null })).status).toBe(200);
    expect((await request(admin, "GET", path)).json.releaseCommand).toBeNull();
  });

  it("refuses an invalid release command, rollback command or timeout", async () => {
    const { admin, project, repoId } = await setup();
    const slug = `app-${rid()}`;
    await request(admin, "POST", `/api/projects/${project.slug}/apps`, appBody(repoId, slug));
    const path = `/api/projects/${project.slug}/apps/${slug}`;
    for (const bad of [
      { releaseCommand: "" },
      { releaseCommand: "   " },
      { releaseCommand: "a\nb" },
      { releaseCommand: "a\u001b[31mb" },
      { releaseCommand: "a\u0000b" },
      { releaseCommand: "x".repeat(1025) },
      { rollbackCommand: "a\nb" },
      { rollbackCommand: "x".repeat(1025) },
      { releaseTimeoutSeconds: 29 },
      { releaseTimeoutSeconds: 1801 },
      { releaseTimeoutSeconds: 60.5 },
    ]) {
      const r = await request(admin, "PATCH", path, bad);
      expect(r.status, JSON.stringify(bad).slice(0, 60)).toBe(400);
    }
    expect((await request(admin, "PATCH", path, { releaseCommand: "x".repeat(1024) })).status).toBe(
      200,
    );
    expect((await request(admin, "PATCH", path, { releaseTimeoutSeconds: 30 })).status).toBe(200);
    expect((await request(admin, "PATCH", path, { releaseTimeoutSeconds: 1800 })).status).toBe(200);
  });

  it("refuses a developer and a viewer changing the release command", async () => {
    const { admin, project, repoId } = await setup();
    const dev = await makeUser();
    const viewer = await makeUser();
    await db()
      .insert(memberships)
      .values([
        { projectId: project.id, userId: dev.id, role: "developer" },
        { projectId: project.id, userId: viewer.id, role: "viewer" },
      ]);
    const slug = `app-${rid()}`;
    await request(admin, "POST", `/api/projects/${project.slug}/apps`, appBody(repoId, slug));
    const path = `/api/projects/${project.slug}/apps/${slug}`;
    for (const u of [dev, viewer]) {
      const r = await request(u, "PATCH", path, { releaseCommand: "rm -rf /" });
      expect(r.status).toBe(403);
    }
    expect((await request(admin, "GET", path)).json.releaseCommand).toBeNull();
  });

  it("hides an app from other projects and non-members", async () => {
    const { admin, project, repoId } = await setup();
    const slug = `app-${rid()}`;
    await request(admin, "POST", `/api/projects/${project.slug}/apps`, appBody(repoId, slug));
    const stranger = await makeUser();
    const theirs = await makeProject([[stranger, "owner"]]);
    expect((await request(stranger, "GET", `/api/projects/${project.slug}/apps`)).status).toBe(404);
    expect(
      (await request(stranger, "GET", `/api/projects/${theirs.slug}/apps/${slug}`)).status,
    ).toBe(404);
  });

  describe("builds", () => {
    async function withApp() {
      const ctx = await setup();
      const dev = await makeUser();
      const viewer = await makeUser();
      const { memberships } = await import("@server/db");
      await db()
        .insert(memberships)
        .values([
          { projectId: ctx.project.id, userId: dev.id, role: "developer" },
          { projectId: ctx.project.id, userId: viewer.id, role: "viewer" },
        ]);
      const slug = `app-${rid()}`;
      await request(ctx.admin, "POST", `/api/projects/${ctx.project.slug}/apps`, {
        ...appBody(ctx.repoId, slug),
      });
      return { ...ctx, dev, viewer, slug };
    }

    it("queues a build and a build job together, copying the sha for 'build again'", async () => {
      const { project, admin: dev, viewer, slug } = await withApp();
      const base = `/api/projects/${project.slug}/apps/${slug}/builds`;
      expect((await request(viewer, "POST", base, {})).status).toBe(403);

      const first = await request(dev, "POST", base, {});
      expect(first.status).toBe(201);
      const firstId = first.json.id as string;
      const sha = "a".repeat(40);
      await db().update(builds).set({ commitSha: sha }).where(eq(builds.id, firstId));

      const again = await request(dev, "POST", base, { fromBuildId: firstId });
      expect(again.status).toBe(201);
      const [row] = await db()
        .select()
        .from(builds)
        .where(eq(builds.id, again.json.id as string));
      expect(row).toMatchObject({ commitSha: sha, trigger: "manual", status: "queued" });
      expect(row?.requestedBy).toBe(dev.id);

      const queued = await db()
        .select()
        .from(jobs)
        .where(sql`${jobs.payload}->>'build_id' = ${again.json.id as string}`);
      expect(queued).toHaveLength(1);
      expect(queued[0]).toMatchObject({
        type: "build",
        projectId: project.id,
        requestedBy: dev.id,
        status: "queued",
      });

      // A build id from elsewhere is not found.
      const bad = await request(dev, "POST", base, {
        fromBuildId: "00000000-0000-4000-8000-000000000000",
      });
      expect(bad.status).toBe(404);

      const list = await request(viewer, "GET", base);
      expect((list.json.builds as unknown[]).length).toBe(2);
      expect(JSON.stringify(list.json)).not.toContain("payload");
      expect((await request(viewer, "GET", `${base}/${firstId}`)).status).toBe(200);
    });

    // ---- SSE ----------------------------------------------------------------

    type Ev = { id?: string; event?: string; data: string };
    function parse(text: string): Ev[] {
      return text
        .split("\n\n")
        .map((chunk) => {
          const ev: Ev = { data: "" };
          for (const line of chunk.split("\n")) {
            if (line.startsWith("id:")) ev.id = line.slice(3).trim();
            else if (line.startsWith("event:")) ev.event = line.slice(6).trim();
            else if (line.startsWith("data:")) ev.data += line.slice(5).trim();
          }
          return ev;
        })
        .filter((e) => e.data || e.event);
    }

    async function stream(user: TestUser, path: string, headers: Record<string, string> = {}) {
      return api.request(path, { headers: { cookie: user.cookie, ...headers } });
    }

    async function readAll(res: Response): Promise<Ev[]> {
      return parse(await res.text());
    }

    async function seedBuild(appSlug: string, projectSlug: string, status: string, lines: number) {
      const [app] = await db()
        .select({ id: (await import("@server/db")).apps.id })
        .from((await import("@server/db")).apps)
        .where(eq((await import("@server/db")).apps.slug, appSlug));
      const [b] = await db()
        .insert(builds)
        .values({ appId: app?.id as string, trigger: "manual", status })
        .returning({ id: builds.id });
      const id = b?.id as string;
      if (lines)
        await db()
          .insert(buildLogLines)
          .values(
            Array.from({ length: lines }, (_, seq) => ({
              buildId: id,
              seq,
              ts: new Date(),
              line: `line ${seq} <b>not html</b>`,
            })),
          );
      return { id, path: `/api/projects/${projectSlug}/apps/${appSlug}/builds/${id}/logs` };
    }

    it("replays a finished build, ends the stream, and resumes from Last-Event-ID", async () => {
      const { project, viewer, slug } = await withApp();
      const { id, path } = await seedBuild(slug, project.slug, "failed", 5);
      await db().update(builds).set({ error: "boom" }).where(eq(builds.id, id));

      const res = await stream(viewer, path);
      expect(res.status).toBe(200);
      expect(res.headers.get("content-type")).toContain("text/event-stream");
      const events = await readAll(res);
      const lines = events.filter((e) => !e.event);
      expect(lines.map((e) => e.id)).toEqual(["0", "1", "2", "3", "4"]);
      expect(JSON.parse(lines[1]?.data ?? "{}").line).toBe("line 1 <b>not html</b>");
      const end = events.at(-1);
      expect(end?.event).toBe("end");
      expect(JSON.parse(end?.data ?? "{}")).toEqual({ status: "failed", error: "boom" });

      const resumed = await readAll(await stream(viewer, path, { "last-event-id": "2" }));
      expect(resumed.filter((e) => !e.event).map((e) => e.id)).toEqual(["3", "4"]);
      expect(resumed.at(-1)?.event).toBe("end");
      expect(logHub.open).toBe(0);
    });

    it("streams new lines as they arrive, then ends when the build finishes", async () => {
      const { project, viewer, slug } = await withApp();
      const { id, path } = await seedBuild(slug, project.slug, "running", 2);
      const res = await stream(viewer, path);
      const reader = res.body?.getReader() as ReadableStreamDefaultReader<Uint8Array>;
      const dec = new TextDecoder();
      let text = "";
      const until = async (pred: (t: string) => boolean) => {
        const deadline = Date.now() + 8000;
        while (!pred(text)) {
          if (Date.now() > deadline) throw new Error(`timed out; got ${text}`);
          const { done, value } = await reader.read();
          if (done) return;
          text += dec.decode(value, { stream: true });
        }
      };

      await until((t) => t.includes("id: 1"));
      expect(text).not.toContain("event: end");

      await db()
        .insert(buildLogLines)
        .values({ buildId: id, seq: 2, ts: new Date(), line: "live line" });
      await db().execute(sql`select pg_notify('build_logs', ${id})`);
      await until((t) => t.includes("live line"));

      await db()
        .update(builds)
        .set({ status: "succeeded", finishedAt: new Date() })
        .where(eq(builds.id, id));
      await db().execute(sql`select pg_notify('build_logs', ${id})`);
      await until((t) => t.includes("event: end"));
      const events = parse(text);
      expect(events.filter((e) => !e.event).map((e) => e.id)).toEqual(["0", "1", "2"]);
      expect(JSON.parse(events.at(-1)?.data ?? "{}").status).toBe("succeeded");
      await reader.cancel();
    });

    it("404s for another project's or another app's build, and 503s over the cap", async () => {
      const { project, viewer, slug } = await withApp();
      const { path } = await seedBuild(slug, project.slug, "succeeded", 1);
      const stranger = await makeUser();
      expect((await stream(stranger, path)).status).toBe(404);
      // Right build id, wrong app.
      const wrong = path.replace(`/apps/${slug}/`, "/apps/no-such-app/");
      expect((await stream(viewer, wrong)).status).toBe(404);
      expect(
        (
          await stream(
            viewer,
            path.replace(
              /builds\/.*\/logs/,
              `builds/${"0".repeat(8)}-0000-4000-8000-000000000000/logs`,
            ),
          )
        ).status,
      ).toBe(404);

      logHub.open = MAX_STREAMS;
      try {
        expect((await stream(viewer, path)).status).toBe(503);
      } finally {
        logHub.open = 0;
      }
    });
  });
});
