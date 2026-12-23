import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  builds,
  changeRequests,
  configSources,
  databaseLinks,
  databases,
  db,
  deployments,
  githubInstallations,
  githubRepos,
  jobs,
  memberships,
} from "@server/db";
import { requestPlanHash } from "@server/deploy-gate";
import { clearRepoCache } from "@server/github/user-repos";
import { PANEL_TO_FILE } from "@server/managed";
import { resetRateLimits } from "@server/ratelimit";
import { and, count, eq, inArray } from "drizzle-orm";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request, type TestUser } from "./helpers";

vi.mock("@server/github/user-token", () => ({ getUserGithubToken: async () => "user-token" }));

const rid = () => randomInt(1_000_000, 2_000_000_000);
const sha = (n: number) => n.toString(16).padStart(40, "0");

// What the fake GitHub says. `head` is the sha every branch resolves to.
const gh = {
  head: sha(0xabc),
  visible: new Set<number>(),
  missingBranch: false,
  installs: [] as number[],
};
function fakeGithub() {
  vi.stubGlobal("fetch", async (input: string | URL) => {
    const url = String(input).replace(/[?&]per_page=100/, "");
    const json = (body: unknown, status = 200) =>
      new Response(JSON.stringify(body), {
        status,
        headers: { "content-type": "application/json" },
      });
    if (url.endsWith("/user/installations")) {
      return json({ installations: gh.installs.map((id) => ({ id })) });
    }
    const m = /\/user\/installations\/(\d+)\/repositories$/.exec(url);
    if (m) {
      const repos = await db()
        .select({ repoId: githubRepos.repoId })
        .from(githubRepos)
        .where(eq(githubRepos.installationId, Number(m[1])));
      return json({
        repositories: repos
          .filter((r) => gh.visible.has(r.repoId))
          .map((r) => ({ id: r.repoId, default_branch: "main" })),
      });
    }
    if (url.includes("/commits/")) {
      if (gh.missingBranch) return json({ message: "Not Found" }, 404);
      return json({ sha: gh.head, commit: { message: "head commit" } });
    }
    return json({}, 404);
  });
}

async function newRepo() {
  const installationId = rid();
  await db()
    .insert(githubInstallations)
    .values({ installationId, accountLogin: `acct-${installationId}`, accountType: "User" });
  const repoId = rid();
  await db()
    .insert(githubRepos)
    .values({
      repoId,
      installationId,
      fullName: `acct/r-${repoId}`,
      private: true,
      defaultBranch: "main",
    });
  gh.installs.push(installationId);
  gh.visible.add(repoId);
  return { repoId, installationId };
}

beforeEach(() => {
  resetRateLimits();
  clearRepoCache();
  gh.head = sha(0xabc);
  gh.visible = new Set();
  gh.installs = [];
  gh.missingBranch = false;
  fakeGithub();
});

// A project with an admin, a developer, a viewer, an outsider, and an app with a
// live deployment.
async function setup() {
  const admin = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const project = await makeProject([
    [admin, "admin"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  const { repoId } = await newRepo();
  const slug = `app-${rid()}`;
  const [app] = await db()
    .insert(apps)
    .values({ projectId: project.id, slug, name: "Web", repoId, productionBranch: "main" })
    .returning({ id: apps.id });
  if (!app) throw new Error("app insert failed");
  const [b] = await db()
    .insert(builds)
    .values({
      appId: app.id,
      commitSha: sha(1),
      trigger: "push",
      status: "succeeded",
      imageRef: `127.0.0.1:5000/p/${slug}:1`,
    })
    .returning({ id: builds.id });
  if (!b) throw new Error("build insert failed");
  const [d] = await db()
    .insert(deployments)
    .values({
      appId: app.id,
      buildId: b.id,
      trigger: "push",
      status: "live",
      imageRef: `127.0.0.1:5000/p/${slug}:1`,
      commitSha: sha(1),
      commitMessage: "first",
      liveAt: new Date(),
      startedAt: new Date(),
    })
    .returning({ id: deployments.id });
  if (!d) throw new Error("deployment insert failed");
  await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, app.id));
  return {
    admin,
    dev,
    viewer,
    outsider,
    project,
    repoId,
    slug,
    appId: app.id,
    buildId: b.id,
    depId: d.id,
    base: `/api/projects/${project.slug}`,
    appBase: `/api/projects/${project.slug}/apps/${slug}`,
  };
}
type S = Awaited<ReturnType<typeof setup>>;

const countOf = async (
  table: typeof builds | typeof deployments | typeof changeRequests,
  appId?: string,
) => {
  const t = table as typeof builds;
  const [r] = await db()
    .select({ n: count() })
    .from(t)
    .where(appId ? eq(t.appId, appId) : undefined);
  return r?.n ?? 0;
};
const jobsOf = (projectId: string, type: string) =>
  db()
    .select()
    .from(jobs)
    .where(and(eq(jobs.projectId, projectId), eq(jobs.type, type)));
const requestsOf = (projectId: string) =>
  db().select().from(changeRequests).where(eq(changeRequests.projectId, projectId));

// The entry points that make builds or deployments, as a caller would reach them.
function entryPoints(s: S, dbSlug: string) {
  return {
    build: () => request(s.dev, "POST", `${s.appBase}/builds`, {}),
    buildFrom: () => request(s.dev, "POST", `${s.appBase}/builds`, { fromBuildId: s.buildId }),
    redeploy: () => request(s.dev, "POST", `${s.appBase}/deployments`, { action: "redeploy" }),
    promote: () => request(s.dev, "POST", `${s.appBase}/deployments/${s.depId}/promote`),
    linked: () => request(s.dev, "POST", `${s.base}/databases/${dbSlug}/redeploy-linked`),
  } as const;
}
// Databases are counted platform-wide (limit 12), so each test removes the ones it made.
const madeDbs: string[] = [];
afterEach(async () => {
  if (madeDbs.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, madeDbs.splice(0)));
});
async function makeDb(s: S, link = true, opts: { configSourceId?: string } = {}) {
  const [d] = await db()
    .insert(databases)
    .values({
      projectId: s.project.id,
      slug: `db${rid()}`,
      kind: "postgres",
      version: "18",
      memoryMb: 64,
      cpuMillis: 100,
      diskQuotaMb: 128,
    })
    .returning({ id: databases.id, slug: databases.slug });
  if (!d) throw new Error("db insert failed");
  madeDbs.push(d.id);
  if (link) {
    await db()
      .insert(databaseLinks)
      .values({
        databaseId: d.id,
        appId: s.appId,
        projectId: s.project.id,
        envKey: "DATABASE_URL",
        configSourceId: opts.configSourceId ?? null,
      });
  }
  return d;
}

describe("the gate: a developer only asks", () => {
  it("every entry point files one request and creates no build, deployment or job", async () => {
    const s = await setup();
    const d = await makeDb(s);
    const ep = entryPoints(s, d.slug);
    const before = {
      builds: await countOf(builds),
      deps: await countOf(deployments),
      buildJobs: (await jobsOf(s.project.id, "build")).length,
      deployJobs: (await jobsOf(s.project.id, "deploy")).length,
    };

    const kinds: Record<string, string> = {};
    for (const name of ["build", "buildFrom", "redeploy", "promote"] as const) {
      const res = await ep[name]();
      expect(res.status, name).toBe(202);
      expect(res.json.requested).toBe(true);
      expect(typeof res.json.changeId).toBe("string");
      kinds[name] = res.json.changeId as string;
    }
    const linked = await ep.linked();
    expect(linked.status).toBe(202);
    expect(linked.json.queued).toEqual([]);
    expect((linked.json.requested as unknown[]).length).toBe(1);

    expect(await countOf(builds)).toBe(before.builds);
    expect(await countOf(deployments)).toBe(before.deps);
    expect((await jobsOf(s.project.id, "build")).length).toBe(before.buildJobs);
    expect((await jobsOf(s.project.id, "deploy")).length).toBe(before.deployJobs);

    const rows = await requestsOf(s.project.id);
    // build (head), build (from a build with its own commit), redeploy, rollback, linked redeploy
    // (the same as the plain redeploy: identical pending request, so no sixth row).
    expect(rows.map((r) => r.kind).sort()).toEqual(["build", "build", "redeploy", "rollback"]);
    for (const r of rows) {
      expect(r.status).toBe("pending");
      expect(r.requestedBy).toBe(s.dev.id);
      expect(r.decidedBy).toBeNull();
      expect(r.plan).toEqual([{ type: "app_deploy", app: s.slug }]);
      expect(r.planHash).toBe(
        requestPlanHash({
          kind: r.kind as "build",
          projectId: s.project.id,
          appId: s.appId,
          commitSha: r.commitSha,
          sourceDeploymentId: r.sourceDeploymentId,
        }),
      );
    }
    // The head build stored the commit resolved when it was asked for.
    const head = rows.find((r) => r.kind === "build" && r.commitSha === gh.head);
    expect(head).toBeTruthy();
    expect(linked.json.requested).toEqual([{ app: s.slug, changeId: kinds.redeploy }]);
  });

  it("returns the identical pending request instead of a second one", async () => {
    const s = await setup();
    const a = await request(s.dev, "POST", `${s.appBase}/deployments`, { action: "redeploy" });
    const b = await request(s.admin === s.dev ? s.dev : s.dev, "POST", `${s.appBase}/deployments`, {
      action: "redeploy",
    });
    expect(a.json.changeId).toBe(b.json.changeId);
    expect((await requestsOf(s.project.id)).length).toBe(1);
    // A build for a different head is a different request.
    const b1 = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    gh.head = sha(0xdef);
    const b2 = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    const b3 = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    expect(b1.json.changeId).not.toBe(b2.json.changeId);
    expect(b2.json.changeId).toBe(b3.json.changeId);
  });

  it("caps pending requests per person across apps, even in parallel", async () => {
    const s = await setup();
    const slugs: string[] = [];
    for (let i = 0; i < 12; i++) {
      const slug = `par-${rid()}`;
      const [a] = await db()
        .insert(apps)
        .values({
          projectId: s.project.id,
          slug,
          name: slug,
          repoId: s.repoId,
          productionBranch: "main",
        })
        .returning({ id: apps.id });
      const [d] = await db()
        .insert(deployments)
        .values({
          appId: a?.id ?? "",
          buildId: s.buildId,
          trigger: "push",
          status: "live",
          imageRef: "x",
          commitSha: sha(1),
          liveAt: new Date(),
        })
        .returning({ id: deployments.id });
      await db()
        .update(apps)
        .set({ currentDeploymentId: d?.id })
        .where(eq(apps.id, a?.id ?? ""));
      slugs.push(slug);
    }
    resetRateLimits();
    const rs = await Promise.all(
      slugs.map((slug) =>
        request(s.dev, "POST", `${s.base}/apps/${slug}/deployments`, { action: "redeploy" }),
      ),
    );
    expect(rs.filter((r) => r.status === 202)).toHaveLength(10);
    expect(rs.filter((r) => r.status === 429)).toHaveLength(2);
  });

  it("caps pending requests per person", async () => {
    const s = await setup();
    for (let i = 0; i < 10; i++) {
      resetRateLimits();
      gh.head = sha(0x1000 + i);
      const r = await request(s.dev, "POST", `${s.appBase}/builds`, {});
      expect(r.status).toBe(202);
    }
    resetRateLimits();
    gh.head = sha(0x2000);
    const over = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    expect(over.status).toBe(429);
    expect(over.json.error).toBe("too_many_pending_requests");
    // An identical one is still answered with the existing request.
    gh.head = sha(0x1000);
    expect((await request(s.dev, "POST", `${s.appBase}/builds`, {})).status).toBe(202);
  });

  it("keeps the existing answer for an approver, and files no request", async () => {
    const s = await setup();
    const d = await makeDb(s);
    const build = await request(s.admin, "POST", `${s.appBase}/builds`, {});
    expect(build.status).toBe(201);
    const redeploy = await request(s.admin, "POST", `${s.appBase}/deployments`, {
      action: "redeploy",
    });
    expect(redeploy.status).toBe(201);
    resetRateLimits();
    const promote = await request(s.admin, "POST", `${s.appBase}/deployments/${s.depId}/promote`);
    expect(promote.status).toBe(201);
    const linked = await request(s.admin, "POST", `${s.base}/databases/${d.slug}/redeploy-linked`);
    // Two deployments are already in flight, so the app is skipped as busy.
    expect(linked.status).toBe(202);
    expect((await jobsOf(s.project.id, "build")).length).toBe(1);
    expect((await jobsOf(s.project.id, "deploy")).length).toBe(2);
    expect((await requestsOf(s.project.id)).length).toBe(0);
  });

  it("refuses a viewer and an outsider at every entry point, creating nothing", async () => {
    const s = await setup();
    const d = await makeDb(s);
    const calls = (u: TestUser) => [
      request(u, "POST", `${s.appBase}/builds`, {}),
      request(u, "POST", `${s.appBase}/builds`, { fromBuildId: s.buildId }),
      request(u, "POST", `${s.appBase}/deployments`, { action: "redeploy" }),
      request(u, "POST", `${s.appBase}/deployments/${s.depId}/promote`),
      request(u, "POST", `${s.base}/databases/${d.slug}/redeploy-linked`),
    ];
    for (const r of await Promise.all(calls(s.viewer))) expect(r.status).toBe(403);
    for (const r of await Promise.all(calls(s.outsider))) expect(r.status).toBe(404);
    expect((await requestsOf(s.project.id)).length).toBe(0);
    expect(await countOf(builds)).toBeGreaterThanOrEqual(1);
    expect((await jobsOf(s.project.id, "build")).length).toBe(0);
    expect((await jobsOf(s.project.id, "deploy")).length).toBe(0);
  });

  it("audits a request, with no email in any response", async () => {
    const s = await setup();
    const r = await request(s.dev, "POST", `${s.appBase}/deployments`, { action: "redeploy" });
    const [row] = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, s.project.id), eq(auditLog.action, "change.request")));
    expect(row?.actorId).toBe(s.dev.id);
    expect(row?.target).toBe(s.slug);
    const list = await request(s.viewer, "GET", `${s.base}/changes`);
    const one = await request(s.viewer, "GET", `${s.base}/changes/${r.json.changeId}`);
    expect(JSON.stringify([list.json, one.json])).not.toContain("@");
    expect(list.json.changes).toHaveLength(1);
    expect((one.json.change as { requestedByLogin: string }).requestedByLogin).toBe(s.dev.login);
  });
});

async function pending(s: S) {
  const r = await request(s.dev, "POST", `${s.appBase}/deployments`, { action: "redeploy" });
  const [row] = await db()
    .select()
    .from(changeRequests)
    .where(eq(changeRequests.id, r.json.changeId as string));
  if (!row) throw new Error("no request");
  return row;
}
const approve = (s: S, u: TestUser, id: string, body: Record<string, unknown>) =>
  request(u, "POST", `${s.base}/changes/${id}/approve`, body);

describe("approve and reject", () => {
  it("moves pending to applying once and queues one change_apply for the approver", async () => {
    const s = await setup();
    const row = await pending(s);
    const res = await approve(s, s.admin, row.id, { planHash: row.planHash });
    expect(res.status).toBe(202);
    const [after] = await db().select().from(changeRequests).where(eq(changeRequests.id, row.id));
    expect(after?.status).toBe("applying");
    expect(after?.decidedBy).toBe(s.admin.id);
    expect(after?.decidedAt).toBeTruthy();
    const j = await jobsOf(s.project.id, "change_apply");
    expect(j).toHaveLength(1);
    expect(j[0]?.requestedBy).toBe(s.admin.id);
    expect(j[0]?.payload).toEqual({ request_id: row.id, plan_hash: row.planHash });
    // Still no build or deployment: the agent makes them.
    expect((await jobsOf(s.project.id, "deploy")).length).toBe(0);
    const again = await approve(s, s.admin, row.id, { planHash: row.planHash });
    expect(again.status).toBe(409);
    expect(again.json.error).toBe("not_pending");
  });

  it("applies once when two approvals arrive at the same time", async () => {
    const s = await setup();
    const row = await pending(s);
    const admin2 = await makeUser();
    await db()
      .insert(memberships)
      .values({ projectId: s.project.id, userId: admin2.id, role: "admin" });
    const rs = await Promise.all([
      approve(s, s.admin, row.id, { planHash: row.planHash }),
      approve(s, admin2, row.id, { planHash: row.planHash }),
    ]);
    expect(rs.map((r) => r.status).sort()).toEqual([202, 409]);
    expect((await jobsOf(s.project.id, "change_apply")).length).toBe(1);
  });

  it("refuses a stale hash and leaves the request pending", async () => {
    const s = await setup();
    const row = await pending(s);
    const res = await approve(s, s.admin, row.id, { planHash: "0".repeat(64) });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("plan_changed");
    const bad = await approve(s, s.admin, row.id, { planHash: "nope" });
    expect(bad.status).toBe(400);
    const [after] = await db().select().from(changeRequests).where(eq(changeRequests.id, row.id));
    expect(after?.status).toBe("pending");
    expect(await jobsOf(s.project.id, "change_apply")).toHaveLength(0);
  });

  it("refuses a developer, a viewer, and someone whose role is gone", async () => {
    const s = await setup();
    const row = await pending(s);
    expect((await approve(s, s.dev, row.id, { planHash: row.planHash })).status).toBe(403);
    expect((await approve(s, s.viewer, row.id, { planHash: row.planHash })).status).toBe(403);
    expect((await request(s.dev, "POST", `${s.base}/changes/${row.id}/reject`)).status).toBe(403);
    // An admin who is demoted, then removed, before clicking.
    const admin2 = await makeUser();
    await db()
      .insert(memberships)
      .values({ projectId: s.project.id, userId: admin2.id, role: "admin" });
    await db()
      .update(memberships)
      .set({ role: "developer" })
      .where(and(eq(memberships.projectId, s.project.id), eq(memberships.userId, admin2.id)));
    expect((await approve(s, admin2, row.id, { planHash: row.planHash })).status).toBe(403);
    await db()
      .delete(memberships)
      .where(and(eq(memberships.projectId, s.project.id), eq(memberships.userId, admin2.id)));
    expect((await approve(s, admin2, row.id, { planHash: row.planHash })).status).toBe(404);
    expect((await approve(s, s.outsider, row.id, { planHash: row.planHash })).status).toBe(404);
    expect(await jobsOf(s.project.id, "change_apply")).toHaveLength(0);
  });

  it("scopes every id to its project", async () => {
    const s = await setup();
    const other = await setup();
    const row = await pending(s);
    // other.admin is an admin of the other project only.
    expect((await request(other.admin, "GET", `${other.base}/changes/${row.id}`)).status).toBe(404);
    expect((await approve(other, other.admin, row.id, { planHash: row.planHash })).status).toBe(
      404,
    );
    expect(
      (await request(other.admin, "POST", `${other.base}/changes/${row.id}/reject`)).status,
    ).toBe(404);
    expect((await request(other.admin, "GET", `${other.base}/changes`)).json.changes).toEqual([]);
    // Wrong project in the URL for a real admin of both is still a 404.
    const both = await makeUser();
    await db()
      .insert(memberships)
      .values([
        { projectId: s.project.id, userId: both.id, role: "admin" },
        { projectId: other.project.id, userId: both.id, role: "admin" },
      ]);
    expect((await approve(other, both, row.id, { planHash: row.planHash })).status).toBe(404);
    const [after] = await db().select().from(changeRequests).where(eq(changeRequests.id, row.id));
    expect(after?.status).toBe("pending");
  });

  it("rejects once", async () => {
    const s = await setup();
    const row = await pending(s);
    const res = await request(s.admin, "POST", `${s.base}/changes/${row.id}/reject`);
    expect(res.status).toBe(200);
    const [after] = await db().select().from(changeRequests).where(eq(changeRequests.id, row.id));
    expect(after?.status).toBe("rejected");
    expect(after?.decidedBy).toBe(s.admin.id);
    expect((await request(s.admin, "POST", `${s.base}/changes/${row.id}/reject`)).status).toBe(409);
    expect((await approve(s, s.admin, row.id, { planHash: row.planHash })).status).toBe(409);
    const filter = await request(s.viewer, "GET", `${s.base}/changes?status=rejected`);
    expect(filter.json.changes).toHaveLength(1);
    expect(
      (await request(s.viewer, "GET", `${s.base}/changes?status=pending`)).json.changes,
    ).toEqual([]);
    expect((await request(s.viewer, "GET", `${s.base}/changes?status=bogus`)).status).toBe(400);
  });

  it("refuses a plan with a problem", async () => {
    const s = await setup();
    const row = await pending(s);
    await db()
      .update(changeRequests)
      .set({ plan: [{ type: "problem", message: "name taken" }] })
      .where(eq(changeRequests.id, row.id));
    const res = await approve(s, s.admin, row.id, { planHash: row.planHash });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("plan_has_problems");
  });
});

describe("removals in an approved push", () => {
  async function pushRequest(s: S, removed: string[]) {
    const [src] = await db()
      .insert(configSources)
      .values({ projectId: s.project.id, repoId: s.repoId, branch: "main" })
      .returning({ id: configSources.id });
    const [row] = await db()
      .insert(changeRequests)
      .values({
        projectId: s.project.id,
        kind: "push",
        repoId: s.repoId,
        branch: "main",
        configSourceId: src?.id,
        commitSha: sha(7),
        plan: [
          { type: "app_deploy", app: s.slug },
          ...removed.map((a) => ({ type: "app_remove", app: a })),
        ],
        planHash: "a".repeat(64),
      })
      .returning({ id: changeRequests.id });
    if (!row) throw new Error("push insert failed");
    return row.id;
  }

  it("needs a choice for every removal, the typed name for delete, and nothing extra", async () => {
    const s = await setup();
    const id = await pushRequest(s, ["old-api", "old-web"]);
    const h = "a".repeat(64);
    const none = await approve(s, s.admin, id, { planHash: h });
    expect(none.status).toBe(422);
    expect(none.json.error).toBe("removals_incomplete");
    expect(none.json.missing).toEqual(["old-api", "old-web"]);
    const partial = await approve(s, s.admin, id, {
      planHash: h,
      removals: { "old-api": { action: "keep" } },
    });
    expect(partial.status).toBe(422);
    expect(partial.json.missing).toEqual(["old-web"]);
    const wrong = await approve(s, s.admin, id, {
      planHash: h,
      removals: {
        "old-api": { action: "delete", confirm: "old-ap" },
        "old-web": { action: "keep" },
      },
    });
    expect(wrong.status).toBe(422);
    expect(wrong.json.mismatch).toEqual(["old-api"]);
    const extra = await approve(s, s.admin, id, {
      planHash: h,
      removals: {
        "old-api": { action: "keep" },
        "old-web": { action: "keep" },
        [s.slug]: { action: "delete", confirm: s.slug },
      },
    });
    expect(extra.status).toBe(422);
    expect(extra.json.unknown).toEqual([s.slug]);
    const [still] = await db().select().from(changeRequests).where(eq(changeRequests.id, id));
    expect(still?.status).toBe("pending");
    expect(await jobsOf(s.project.id, "change_apply")).toHaveLength(0);

    const ok = await approve(s, s.admin, id, {
      planHash: h,
      removals: {
        "old-api": { action: "delete", confirm: "old-api" },
        "old-web": { action: "keep" },
      },
    });
    expect(ok.status).toBe(202);
    const [done] = await db().select().from(changeRequests).where(eq(changeRequests.id, id));
    expect(done?.decisionInput).toEqual({ removals: { "old-api": "delete", "old-web": "keep" } });
  });

  it("does not treat Object.prototype names as answered (an app called constructor)", async () => {
    const s = await setup();
    const id = await pushRequest(s, ["constructor"]);
    const h = "a".repeat(64);
    const none = await approve(s, s.admin, id, { planHash: h });
    expect(none.status).toBe(422);
    expect(none.json.missing).toEqual(["constructor"]);
    const ok = await approve(s, s.admin, id, {
      planHash: h,
      removals: { constructor: { action: "keep" } },
    });
    expect(ok.status).toBe(202);
    const [done] = await db().select().from(changeRequests).where(eq(changeRequests.id, id));
    expect(Object.hasOwn(done?.decisionInput as object, "removals")).toBe(true);
    expect(JSON.stringify(done?.decisionInput)).toBe('{"removals":{"constructor":"keep"}}');
  });

  it("refuses removals when the plan has none", async () => {
    const s = await setup();
    const id = await pushRequest(s, []);
    const res = await approve(s, s.admin, id, {
      planHash: "a".repeat(64),
      removals: { [s.slug]: { action: "delete", confirm: s.slug } },
    });
    expect(res.status).toBe(422);
    expect(res.json.unknown).toEqual([s.slug]);
  });
});

describe("config sources", () => {
  const connect = (s: S, u: TestUser, body: Record<string, unknown>) =>
    request(u, "POST", `${s.base}/config-sources`, body);

  it("connects: a source row and one config_sync job with no requester", async () => {
    const s = await setup();
    const { repoId } = await newRepo();
    gh.head = sha(0x77);
    const res = await connect(s, s.admin, { repoId, branch: "main" });
    expect(res.status).toBe(201);
    const [src] = await db().select().from(configSources).where(eq(configSources.repoId, repoId));
    expect(src?.projectId).toBe(s.project.id);
    expect(src?.status).toBe("waiting");
    expect(src?.connectedBy).toBe(s.admin.id);
    const j = await jobsOf(s.project.id, "config_sync");
    expect(j).toHaveLength(1);
    expect(j[0]?.requestedBy).toBeNull();
    expect(j[0]?.payload).toEqual({ config_source_id: src?.id, commit_sha: sha(0x77) });
    const list = await request(s.viewer, "GET", `${s.base}/config-sources`);
    expect(list.json.sources).toHaveLength(1);
    expect(JSON.stringify(list.json)).not.toContain("@");
    const [a] = await db()
      .select()
      .from(auditLog)
      .where(
        and(eq(auditLog.projectId, s.project.id), eq(auditLog.action, "config_source.connect")),
      );
    expect(a?.actorId).toBe(s.admin.id);
  });

  it("refuses a developer, a viewer, a repo the user cannot use, and a missing branch", async () => {
    const s = await setup();
    const { repoId } = await newRepo();
    expect((await connect(s, s.dev, { repoId, branch: "main" })).status).toBe(403);
    expect((await connect(s, s.viewer, { repoId, branch: "main" })).status).toBe(403);
    expect((await connect(s, s.outsider, { repoId, branch: "main" })).status).toBe(404);
    gh.visible.delete(repoId);
    clearRepoCache();
    expect((await connect(s, s.admin, { repoId, branch: "main" })).json.error).toBe(
      "repo_not_available",
    );
    gh.visible.add(repoId);
    clearRepoCache();
    gh.missingBranch = true;
    expect((await connect(s, s.admin, { repoId, branch: "nope" })).json.error).toBe(
      "branch_not_found",
    );
    expect((await connect(s, s.admin, { repoId, branch: "" })).status).toBe(400);
    expect(await db().select().from(configSources).where(eq(configSources.repoId, repoId))).toEqual(
      [],
    );
    expect(await jobsOf(s.project.id, "config_sync")).toHaveLength(0);
  });

  it("answers 409 for a repo connected elsewhere without saying where", async () => {
    const s = await setup();
    const other = await setup();
    const { repoId } = await newRepo();
    expect((await connect(other, other.admin, { repoId, branch: "main" })).status).toBe(201);
    const res = await connect(s, s.admin, { repoId, branch: "main" });
    expect(res.status).toBe(409);
    expect(res.json).toEqual({ error: "repo_already_connected" });
    // Nor does it show up in the other project's lists.
    expect((await request(s.admin, "GET", `${s.base}/config-sources`)).json.sources).toEqual([]);
    // Same project connecting again gets the same plain answer.
    expect((await connect(other, other.admin, { repoId, branch: "dev" })).json.error).toBe(
      "repo_already_connected",
    );
  });

  it("disconnects: supersedes its pending push, frees the apps, keeps their values", async () => {
    const s = await setup();
    const [src] = await db()
      .insert(configSources)
      .values({ projectId: s.project.id, repoId: s.repoId, branch: "main" })
      .returning({ id: configSources.id });
    await db()
      .update(apps)
      .set({ configSourceId: src?.id, managedFields: ["memory", "port"], memoryMb: 512 })
      .where(eq(apps.id, s.appId));
    const [push] = await db()
      .insert(changeRequests)
      .values({
        projectId: s.project.id,
        kind: "push",
        repoId: s.repoId,
        branch: "main",
        configSourceId: src?.id,
        commitSha: sha(5),
        planHash: "b".repeat(64),
      })
      .returning({ id: changeRequests.id });
    const other = await setup();
    expect(
      (await request(other.admin, "DELETE", `${other.base}/config-sources/${src?.id}`)).status,
    ).toBe(404);
    expect((await request(s.dev, "DELETE", `${s.base}/config-sources/${src?.id}`)).status).toBe(
      403,
    );
    const res = await request(s.admin, "DELETE", `${s.base}/config-sources/${src?.id}`);
    expect(res.status).toBe(200);
    const [p] = await db()
      .select()
      .from(changeRequests)
      .where(eq(changeRequests.id, push?.id ?? ""));
    expect(p?.status).toBe("superseded");
    const [app] = await db().select().from(apps).where(eq(apps.id, s.appId));
    expect(app?.configSourceId).toBeNull();
    expect(app?.managedFields).toEqual([]);
    expect(app?.memoryMb).toBe(512);
    expect(
      await db()
        .select()
        .from(configSources)
        .where(eq(configSources.id, src?.id ?? "")),
    ).toEqual([]);
    expect((await request(s.admin, "DELETE", `${s.base}/config-sources/${src?.id}`)).status).toBe(
      404,
    );
  });
});

describe("managed_by_file", () => {
  async function owned(s: S, fields: string[]) {
    const [src] = await db()
      .insert(configSources)
      .values({ projectId: s.project.id, repoId: s.repoId, branch: "main" })
      .returning({ id: configSources.id });
    await db()
      .update(apps)
      .set({ configSourceId: src?.id, managedFields: fields })
      .where(eq(apps.id, s.appId));
    return src?.id as string;
  }
  const patchValue: Record<string, unknown> = {
    rootDir: "sub",
    port: 9000,
    healthPath: "/up",
    healthTimeoutSeconds: 30,
    memoryMb: 128,
    cpuMillis: 200,
    readOnlyRootfs: true,
    releaseCommand: "npx prisma migrate deploy",
    releaseTimeoutSeconds: 300,
    rollbackCommand: "npx knex migrate:down",
  };

  for (const [panelField, key] of Object.entries(PANEL_TO_FILE)) {
    it(`refuses ${panelField} (file key ${key}) and allows the rest`, async () => {
      const s = await setup();
      await owned(s, [key]);
      const res = await request(s.admin, "PATCH", s.appBase, {
        [panelField]: patchValue[panelField],
      });
      expect(res.status).toBe(409);
      expect(res.json.error).toBe("managed_by_file");
      expect(res.json.fields).toEqual([key]);
      expect(res.json.panelFields).toEqual([panelField]);
      // A mixed edit is refused whole.
      const mixed = await request(s.admin, "PATCH", s.appBase, {
        [panelField]: patchValue[panelField],
        ...(panelField === "port" ? { memoryMb: 128 } : { port: 9000 }),
      });
      expect(mixed.status).toBe(409);
      // A field the file did not write stays editable.
      const free = panelField === "port" ? { memoryMb: 128 } : { port: 9000 };
      expect((await request(s.admin, "PATCH", s.appBase, free)).status).toBe(200);
    });
  }

  it("refuses moving the branch of a file-owned app, even with no field owned", async () => {
    const s = await setup();
    await owned(s, []);
    const res = await request(s.admin, "PATCH", s.appBase, { productionBranch: "other" });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("managed_by_file");
    const [a] = await db().select().from(apps).where(eq(apps.id, s.appId));
    expect(a?.productionBranch).toBe("main");
  });

  it("exposes ownership on the app so the UI can say so", async () => {
    const s = await setup();
    await owned(s, ["memory"]);
    const res = await request(s.viewer, "GET", s.appBase);
    expect(res.json.managedFields).toEqual(["memory"]);
    expect(res.json.configSourceId).toBeTruthy();
  });

  it("refuses unlinking a file-owned link, and any link edit while the file owns databases", async () => {
    const s = await setup();
    const srcId = await owned(s, []);
    const d = await makeDb(s, true, { configSourceId: srcId });
    const url = `${s.base}/databases/${d.slug}/links/${s.slug}`;
    const del = await request(s.admin, "DELETE", url);
    expect(del.status).toBe(409);
    expect(del.json.error).toBe("managed_by_file");
    expect((await request(s.admin, "PUT", url, { envKey: "OTHER_URL" })).status).toBe(409);
    expect(
      await db().select().from(databaseLinks).where(eq(databaseLinks.databaseId, d.id)),
    ).toHaveLength(1);

    // Once the file owns `databases`, even a plain link is theirs.
    const s2 = await setup();
    const src2 = await owned(s2, ["databases"]);
    expect(src2).toBeTruthy();
    const plain = await makeDb(s2, true);
    const url2 = `${s2.base}/databases/${plain.slug}/links/${s2.slug}`;
    expect((await request(s2.admin, "DELETE", url2)).status).toBe(409);
    const fresh = await makeDb(s2, false);
    const put = await request(
      s2.admin,
      "PUT",
      `${s2.base}/databases/${fresh.slug}/links/${s2.slug}`,
      {},
    );
    expect(put.status).toBe(409);
    expect(put.json.fields).toEqual(["databases"]);
  });

  it("still lets an app that owns nothing about databases link and unlink", async () => {
    const s = await setup();
    await owned(s, ["memory"]);
    const d = await makeDb(s, false);
    const url = `${s.base}/databases/${d.slug}/links/${s.slug}`;
    expect((await request(s.admin, "PUT", url, {})).status).toBe(200);
    expect((await request(s.admin, "DELETE", url)).status).toBe(200);
  });

  it("flags the delete of a file-owned app, which the next push would create again", async () => {
    const s = await setup();
    const plain = await request(s.admin, "DELETE", s.appBase, { confirm: s.slug });
    expect(plain.status).toBe(202);
    expect(plain.json.managedByFile).toBe(false);
    const s2 = await setup();
    await owned(s2, ["memory"]);
    const res = await request(s2.admin, "DELETE", s2.appBase, { confirm: s2.slug });
    expect(res.status).toBe(202);
    expect(res.json.managedByFile).toBe(true);
  });
});

// A new deployment of the app goes live now: the old live one becomes superseded.
async function goLive(s: S, at = new Date()) {
  await db()
    .update(deployments)
    .set({ status: "superseded" })
    .where(and(eq(deployments.appId, s.appId), eq(deployments.status, "live")));
  const [d] = await db()
    .insert(deployments)
    .values({
      appId: s.appId,
      buildId: s.buildId,
      trigger: "push",
      status: "live",
      imageRef: `127.0.0.1:5000/p/${s.slug}:new`,
      commitSha: sha(0x77),
      commitMessage: "newer code",
      liveAt: at,
      startedAt: at,
    })
    .returning({ id: deployments.id });
  if (!d) throw new Error("deployment insert failed");
  await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, s.appId));
  return d.id;
}
const one = async (id: string) => {
  const [r] = await db().select().from(changeRequests).where(eq(changeRequests.id, id));
  return r;
};
const nothingApplied = async (s: S) =>
  expect((await jobsOf(s.project.id, "change_apply")).length).toBe(0);

describe("stale requests", () => {
  it("refuses a redeploy once something else went live, closes it, and writes nothing else", async () => {
    const s = await setup();
    const row = await pending(s);
    await goLive(s);
    const detail = await request(s.admin, "GET", `${s.base}/changes/${row.id}`);
    const f = (detail.json.change as { freshness: { outOfDate: string; live: { id: string } } })
      .freshness;
    expect(f.outOfDate).toBe("live_changed");
    const res = await approve(s, s.admin, row.id, { planHash: row.planHash });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("request_stale");
    expect(res.json.reason).toBe("live_changed");
    expect(typeof res.json.message).toBe("string");
    const after = await one(row.id);
    expect(after?.status).toBe("superseded");
    expect(after?.error).toContain("older code");
    await nothingApplied(s);
    expect((await jobsOf(s.project.id, "deploy")).length).toBe(0);
    // Closed means closed: not_pending for both decisions.
    const again = await approve(s, s.admin, row.id, { planHash: row.planHash });
    expect(again.status).toBe(409);
    expect(again.json.error).toBe("not_pending");
    const rej = await request(s.admin, "POST", `${s.base}/changes/${row.id}/reject`);
    expect(rej.status).toBe(409);
    expect(rej.json.error).toBe("not_pending");
  });

  it("an out of date waiting request can still be rejected", async () => {
    const s = await setup();
    const row = await pending(s);
    await goLive(s);
    const rej = await request(s.admin, "POST", `${s.base}/changes/${row.id}/reject`);
    expect(rej.status).toBe(200);
    expect((await one(row.id))?.status).toBe("rejected");
  });

  it("approves a redeploy while its source is still the live deployment", async () => {
    const s = await setup();
    const row = await pending(s);
    const res = await approve(s, s.admin, row.id, { planHash: row.planHash });
    expect(res.status).toBe(202);
    const d = await request(s.admin, "GET", `${s.base}/changes/${row.id}`);
    expect((d.json.change as { freshness: { outOfDate: unknown } }).freshness.outOfDate).toBeNull();
  });

  it("refuses a build when a newer deployment went live after it was asked for", async () => {
    const s = await setup();
    const asked = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    const id = asked.json.changeId as string;
    const row = await one(id);
    await goLive(s, new Date(Date.now() + 5_000));
    const res = await approve(s, s.admin, id, { planHash: row?.planHash });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("request_stale");
    expect(res.json.reason).toBe("newer_live");
    expect((await one(id))?.status).toBe("superseded");
    await nothingApplied(s);
  });

  it("approves a build when what is live went live before it was asked for", async () => {
    const s = await setup();
    await goLive(s, new Date(Date.now() - 60_000));
    const asked = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    const id = asked.json.changeId as string;
    const row = await one(id);
    const res = await approve(s, s.admin, id, { planHash: row?.planHash });
    expect(res.status).toBe(202);
  });

  it("allows a rollback to an older deployment and says it is older", async () => {
    const s = await setup();
    await goLive(s);
    const asked = await request(s.dev, "POST", `${s.appBase}/deployments/${s.depId}/promote`);
    expect(asked.status).toBe(202);
    const id = asked.json.changeId as string;
    const d = await request(s.admin, "GET", `${s.base}/changes/${id}`);
    const f = (d.json.change as { freshness: { outOfDate: unknown; olderThanLive: boolean } })
      .freshness;
    expect(f.outOfDate).toBeNull();
    expect(f.olderThanLive).toBe(true);
    const row = await one(id);
    const res = await approve(s, s.admin, id, { planHash: row?.planHash });
    expect(res.status).toBe(202);
    expect((await one(id))?.status).toBe("applying");
  });

  it("a rejected or superseded request gives not_pending when approved", async () => {
    const s = await setup();
    const a = await pending(s);
    expect((await request(s.admin, "POST", `${s.base}/changes/${a.id}/reject`)).status).toBe(200);
    const r1 = await approve(s, s.admin, a.id, { planHash: a.planHash });
    expect(r1.status).toBe(409);
    expect(r1.json.error).toBe("not_pending");
    await db()
      .update(changeRequests)
      .set({ status: "superseded", error: "replaced" })
      .where(eq(changeRequests.id, a.id));
    const r2 = await approve(s, s.admin, a.id, { planHash: a.planHash });
    expect(r2.status).toBe(409);
    expect(r2.json.error).toBe("not_pending");
    await nothingApplied(s);
  });
});

describe("branch names in routes", () => {
  const bad = [
    "..",
    "a/../b",
    "../x",
    "a//b",
    "a b",
    "x\ty",
    "a~1",
    "a.lock",
    "-x",
    "a/.b",
    "a@{1}",
  ];

  it("connecting a repo refuses bad branch names before anything else", async () => {
    const s = await setup();
    const { repoId } = await newRepo();
    for (const branch of bad) {
      const res = await request(s.admin, "POST", `${s.base}/config-sources`, { repoId, branch });
      expect(res.status, branch).toBe(400);
    }
    expect(await db().select().from(configSources).where(eq(configSources.repoId, repoId))).toEqual(
      [],
    );
  });

  it("creating and editing an app refuses bad branch names", async () => {
    const s = await setup();
    for (const productionBranch of bad) {
      const created = await request(s.admin, "POST", `${s.base}/apps`, {
        name: "X",
        slug: `x-${rid()}`,
        repoId: s.repoId,
        productionBranch,
      });
      expect(created.status, productionBranch).toBe(400);
      const patched = await request(s.admin, "PATCH", s.appBase, { productionBranch });
      expect(patched.status, productionBranch).toBe(400);
    }
    const ok = await request(s.admin, "PATCH", s.appBase, { productionBranch: "release-2026.1" });
    expect(ok.status).toBe(200);
  });

  it("real names work, and a bad name already stored fails cleanly without calling GitHub", async () => {
    const s = await setup();
    for (const productionBranch of ["feature/x", "v1.2", "release-2026.1"]) {
      expect((await request(s.admin, "PATCH", s.appBase, { productionBranch })).status).toBe(200);
      resetRateLimits();
      const r = await request(s.dev, "POST", `${s.appBase}/builds`, {});
      expect(r.status, productionBranch).toBe(202);
    }
    await db().update(apps).set({ productionBranch: "../../user" }).where(eq(apps.id, s.appId));
    const urls: string[] = [];
    const inner = globalThis.fetch;
    vi.stubGlobal("fetch", async (u: string | URL, init?: RequestInit) => {
      urls.push(String(u));
      return inner(u, init);
    });
    resetRateLimits();
    const res = await request(s.dev, "POST", `${s.appBase}/builds`, {});
    expect(res.status).toBe(400);
    expect(res.json.error).toBe("invalid_branch");
    expect(urls.filter((u) => u.includes("/commits/"))).toEqual([]);
  });
});

describe("only builds and deploys create builds, deployments and deploy jobs", () => {
  it("env, settings, domain and link changes create none of them", async () => {
    const s = await setup();
    const d = await makeDb(s, false);
    const before = {
      b: await countOf(builds),
      d: await countOf(deployments),
      cr: await countOf(changeRequests),
      jb: (await jobsOf(s.project.id, "build")).length,
      jd: (await jobsOf(s.project.id, "deploy")).length,
      ja: (await jobsOf(s.project.id, "change_apply")).length,
    };
    const calls = [
      request(s.dev, "PUT", `${s.base}/env`, { vars: [{ key: "A_KEY", value: "v" }] }),
      request(s.dev, "PUT", `${s.appBase}/env`, { vars: [{ key: "B_KEY", value: "v" }] }),
      request(s.admin, "PATCH", s.appBase, { port: 9001, memoryMb: 512 }),
      request(s.admin, "PUT", `${s.base}/databases/${d.slug}/links/${s.slug}`, {}),
      request(s.admin, "POST", `${s.appBase}/domains`, {
        hostname: `h${rid()}.example.test`,
        mode: "saas",
      }),
    ];
    const rs = await Promise.all(calls);
    // The domain call may be refused (503 or 409) when Cloudflare is not set up in tests; it
    // must not be a crash, and it must create nothing either way.
    for (const r of rs) expect(r.status).not.toBe(500);
    // The ones that cannot depend on Cloudflare really succeeded.
    expect(rs[2]?.status).toBe(200);
    expect(rs[3]?.status).toBe(200);
    expect(await countOf(builds)).toBe(before.b);
    expect(await countOf(deployments)).toBe(before.d);
    expect(await countOf(changeRequests)).toBe(before.cr);
    expect((await jobsOf(s.project.id, "build")).length).toBe(before.jb);
    expect((await jobsOf(s.project.id, "deploy")).length).toBe(before.jd);
    expect((await jobsOf(s.project.id, "change_apply")).length).toBe(before.ja);
  });
});
