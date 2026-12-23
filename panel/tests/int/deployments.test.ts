import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  builds,
  db,
  deploymentLogLines,
  deployments,
  envVars,
  githubInstallations,
  githubRepos,
  jobs,
} from "@server/db";
import { and, eq, sql } from "drizzle-orm";
import { describe, expect, it } from "vitest";
import { makeProject, makeUser, request, type TestUser } from "./helpers";

const rid = () => randomInt(1_000_000, 2_000_000_000);

// A project with one member per role and an app with two builds and
// deployments: an earlier one that went live (now superseded) and the live one.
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
  const slug = `app-${rid()}`;
  const [app] = await db()
    .insert(apps)
    .values({ projectId: project.id, slug, name: "Web", repoId, productionBranch: "main" })
    .returning({ id: apps.id });
  if (!app) throw new Error("app insert failed");

  const mkBuild = async (sha: string, pruned = false) => {
    const [b] = await db()
      .insert(builds)
      .values({
        appId: app.id,
        commitSha: sha,
        trigger: "push",
        status: "succeeded",
        imageRef: `127.0.0.1:5000/p/${slug}:${sha}`,
        imagePrunedAt: pruned ? new Date() : null,
      })
      .returning({ id: builds.id });
    if (!b) throw new Error("build insert failed");
    return b.id;
  };
  const mkDep = async (buildId: string, sha: string, status: string, liveAt: Date | null) => {
    const [d] = await db()
      .insert(deployments)
      .values({
        appId: app.id,
        buildId,
        trigger: "push",
        status,
        imageRef: `127.0.0.1:5000/p/${slug}:${sha}`,
        commitSha: sha,
        commitMessage: `commit ${sha}`,
        liveAt,
        startedAt: liveAt,
      })
      .returning({ id: deployments.id });
    if (!d) throw new Error("deployment insert failed");
    return d.id;
  };

  const oldBuild = await mkBuild("a".repeat(40));
  const prunedBuild = await mkBuild("b".repeat(40), true);
  const newBuild = await mkBuild("c".repeat(40));
  const past = new Date(Date.now() - 3600_000);
  const oldDep = await mkDep(oldBuild, "a".repeat(40), "superseded", past);
  const prunedDep = await mkDep(prunedBuild, "b".repeat(40), "superseded", past);
  const failedDep = await mkDep(newBuild, "d".repeat(40), "failed", null);
  const liveDep = await mkDep(newBuild, "c".repeat(40), "live", new Date());
  await db().update(apps).set({ currentDeploymentId: liveDep }).where(eq(apps.id, app.id));

  const base = `/api/projects/${project.slug}/apps/${slug}`;
  return {
    admin,
    dev,
    viewer,
    outsider,
    project,
    slug,
    appId: app.id,
    base,
    oldDep,
    prunedDep,
    failedDep,
    liveDep,
  };
}

const jobsOf = (projectId: string, type: string) =>
  db()
    .select()
    .from(jobs)
    .where(and(eq(jobs.projectId, projectId), eq(jobs.type, type)));
const auditOf = (projectId: string, action: string) =>
  db()
    .select()
    .from(auditLog)
    .where(and(eq(auditLog.projectId, projectId), eq(auditLog.action, action)));

describe("deployments list and detail", () => {
  it("lists deployments with image availability and the current one", async () => {
    const s = await setup();
    const res = await request(s.viewer, "GET", `${s.base}/deployments`);
    expect(res.status).toBe(200);
    expect(res.json.currentDeploymentId).toBe(s.liveDep);
    const rows = res.json.deployments as Array<{ id: string; imageAvailable: boolean }>;
    expect(rows).toHaveLength(4);
    expect(rows.find((r) => r.id === s.prunedDep)?.imageAvailable).toBe(false);
    expect(rows.find((r) => r.id === s.oldDep)?.imageAvailable).toBe(true);

    const one = await request(s.viewer, "GET", `${s.base}/deployments/${s.liveDep}`);
    expect(one.status).toBe(200);
    expect(one.json.status).toBe("live");
  });

  it("gives outsiders a 404 and other apps' deployments a 404", async () => {
    const s = await setup();
    const o = await setup();
    expect((await request(s.outsider, "GET", `${s.base}/deployments`)).status).toBe(404);
    expect((await request(s.admin, "GET", `${s.base}/deployments/${o.liveDep}`)).status).toBe(404);
  });

  it("adds liveUrl, currentDeployment and needsRedeploy to the app", async () => {
    const s = await setup();
    const a = await request(s.viewer, "GET", s.base);
    expect(a.json.liveUrl).toBe(`https://${s.slug}-app.platform.test`);
    expect((a.json.currentDeployment as { id: string }).id).toBe(s.liveDep);
    expect(a.json.needsRedeploy).toBe(false);

    await db()
      .insert(envVars)
      .values({
        projectId: s.project.id,
        appId: s.appId,
        key: "FOO",
        sealedValue: Buffer.from("x"),
        keyId: "k1",
      });
    const b = await request(s.viewer, "GET", s.base);
    expect(b.json.needsRedeploy).toBe(true);
    const list = await request(s.viewer, "GET", `/api/projects/${s.project.slug}/apps`);
    expect((list.json.apps as Array<{ needsRedeploy: boolean }>)[0]?.needsRedeploy).toBe(true);
  });
});

describe("redeploy", () => {
  it("refuses a viewer and queues nothing", async () => {
    const s = await setup();
    const res = await request(s.viewer, "POST", `${s.base}/deployments`, { action: "redeploy" });
    expect(res.status).toBe(403);
    expect(await jobsOf(s.project.id, "deploy")).toHaveLength(0);
  });

  it("queues a deployment and a deploy job from the live build", async () => {
    const s = await setup();
    const res = await request(s.admin, "POST", `${s.base}/deployments`, { action: "redeploy" });
    expect(res.status).toBe(201);
    const id = res.json.id as string;
    const [d] = await db().select().from(deployments).where(eq(deployments.id, id));
    expect(d).toMatchObject({
      status: "queued",
      trigger: "redeploy",
      appId: s.appId,
      requestedBy: s.admin.id,
      commitSha: "c".repeat(40),
    });
    const [live] = await db().select().from(deployments).where(eq(deployments.id, s.liveDep));
    expect(d?.buildId).toBe(live?.buildId);
    expect(d?.imageRef).toBe(live?.imageRef);

    const queued = await jobsOf(s.project.id, "deploy");
    expect(queued).toHaveLength(1);
    expect(queued[0]?.payload).toEqual({ deployment_id: id });
    expect(queued[0]?.requestedBy).toBe(s.admin.id);
    expect(await auditOf(s.project.id, "deploy.redeploy")).toHaveLength(1);
  });

  it("refuses with 409 when nothing is live, and for a bad body", async () => {
    const s = await setup();
    await db().update(apps).set({ currentDeploymentId: null }).where(eq(apps.id, s.appId));
    const res = await request(s.admin, "POST", `${s.base}/deployments`, { action: "redeploy" });
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("nothing_to_redeploy");
    expect((await request(s.admin, "POST", `${s.base}/deployments`, { action: "x" })).status).toBe(
      400,
    );
    expect(await jobsOf(s.project.id, "deploy")).toHaveLength(0);
  });
});

describe("promote", () => {
  const path = (s: { base: string }, id: string) => `${s.base}/deployments/${id}/promote`;

  it("refuses a viewer", async () => {
    const s = await setup();
    expect((await request(s.viewer, "POST", path(s, s.oldDep))).status).toBe(403);
    expect(await jobsOf(s.project.id, "deploy")).toHaveLength(0);
  });

  it("queues a rollback deployment for an earlier successful one", async () => {
    const s = await setup();
    const res = await request(s.admin, "POST", path(s, s.oldDep));
    expect(res.status).toBe(201);
    const id = res.json.id as string;
    const [d] = await db().select().from(deployments).where(eq(deployments.id, id));
    expect(d).toMatchObject({
      status: "queued",
      trigger: "rollback",
      commitSha: "a".repeat(40),
      requestedBy: s.admin.id,
    });
    expect(d?.imageRef).toContain(`:${"a".repeat(40)}`);
    const queued = await jobsOf(s.project.id, "deploy");
    expect(queued.map((j) => j.payload)).toEqual([{ deployment_id: id }]);
    expect(await auditOf(s.project.id, "deploy.promote")).toHaveLength(1);
  });

  it("refuses a deployment that never went live with 400", async () => {
    const s = await setup();
    const res = await request(s.admin, "POST", path(s, s.failedDep));
    expect(res.status).toBe(400);
    expect(res.json.error).toBe("never_live");
  });

  it("refuses a pruned image with 409", async () => {
    const s = await setup();
    const res = await request(s.admin, "POST", path(s, s.prunedDep));
    expect(res.status).toBe(409);
    expect(res.json.error).toBe("image_pruned");
    expect(await jobsOf(s.project.id, "deploy")).toHaveLength(0);
  });

  it("gives 404 for another app's deployment and for outsiders", async () => {
    const s = await setup();
    const o = await setup();
    expect((await request(s.admin, "POST", path(s, o.oldDep))).status).toBe(404);
    expect((await request(s.outsider, "POST", path(s, s.oldDep))).status).toBe(404);
  });
});

describe("delete app", () => {
  it("refuses a viewer and a developer", async () => {
    const s = await setup();
    for (const u of [s.viewer, s.dev] as TestUser[]) {
      const res = await request(u, "DELETE", s.base, { confirm: s.slug });
      expect(res.status).toBe(403);
    }
    expect(await jobsOf(s.project.id, "delete_app")).toHaveLength(0);
  });

  it("refuses a wrong confirmation with 400", async () => {
    const s = await setup();
    expect((await request(s.admin, "DELETE", s.base, { confirm: "nope" })).status).toBe(400);
    expect((await request(s.admin, "DELETE", s.base, {})).status).toBe(400);
    const [a] = await db().select().from(apps).where(eq(apps.id, s.appId));
    expect(a?.status).toBe("active");
  });

  it("marks the app deleting, queues delete_app and audits, keeping the row", async () => {
    const s = await setup();
    const res = await request(s.admin, "DELETE", s.base, { confirm: s.slug });
    expect(res.status).toBe(202);
    const [a] = await db().select().from(apps).where(eq(apps.id, s.appId));
    expect(a?.status).toBe("deleting");
    const queued = await jobsOf(s.project.id, "delete_app");
    expect(queued.map((j) => j.payload)).toEqual([{ app_id: s.appId }]);
    expect(queued[0]?.requestedBy).toBe(s.admin.id);
    expect(await auditOf(s.project.id, "app.delete")).toHaveLength(1);

    // A second delete, redeploy or promote is refused.
    expect((await request(s.admin, "DELETE", s.base, { confirm: s.slug })).status).toBe(409);
    expect(
      (await request(s.admin, "POST", `${s.base}/deployments`, { action: "redeploy" })).status,
    ).toBe(409);
    expect(
      (await request(s.admin, "POST", `${s.base}/deployments/${s.oldDep}/promote`)).status,
    ).toBe(409);
    expect(await jobsOf(s.project.id, "delete_app")).toHaveLength(1);
  });

  it("gives outsiders a 404", async () => {
    const s = await setup();
    expect((await request(s.outsider, "DELETE", s.base, { confirm: s.slug })).status).toBe(404);
  });
});

describe("app settings patch", () => {
  it("accepts health settings, refuses bad ones, and queues no deploy", async () => {
    const s = await setup();
    const ok = await request(s.admin, "PATCH", s.base, {
      healthPath: "/healthz",
      healthTimeoutSeconds: 120,
      readOnlyRootfs: false,
    });
    expect(ok.status).toBe(200);
    const one = await request(s.admin, "GET", s.base);
    expect(one.json).toMatchObject({
      healthPath: "/healthz",
      healthTimeoutSeconds: 120,
      readOnlyRootfs: false,
    });
    expect((await request(s.admin, "PATCH", s.base, { healthPath: null })).status).toBe(200);
    for (const bad of [
      { healthPath: "nope" },
      { healthTimeoutSeconds: 5 },
      { healthTimeoutSeconds: 301 },
    ]) {
      expect((await request(s.admin, "PATCH", s.base, bad)).status, JSON.stringify(bad)).toBe(400);
    }
    expect((await request(s.dev, "PATCH", s.base, { readOnlyRootfs: true })).status).toBe(403);
    expect(await jobsOf(s.project.id, "deploy")).toHaveLength(0);
  });
});

describe("deployment logs (SSE)", () => {
  it("replays lines then ends for a finished deployment, and honours Last-Event-ID", async () => {
    const s = await setup();
    await db()
      .insert(deploymentLogLines)
      .values(
        [0, 1, 2].map((seq) => ({
          deploymentId: s.oldDep,
          seq,
          ts: new Date(),
          line: `line ${seq}`,
        })),
      );
    const { api } = await import("@server/app");
    const get = async (headers: Record<string, string> = {}) => {
      const res = await api.request(`${s.base}/deployments/${s.oldDep}/logs`, {
        headers: { cookie: s.viewer.cookie, ...headers },
      });
      expect(res.status).toBe(200);
      return res.text();
    };
    const all = await get();
    expect(all).toContain("line 0");
    expect(all).toContain("line 2");
    expect(all).toContain("event: end");
    const rest = await get({ "last-event-id": "1" });
    expect(rest).not.toContain("line 1");
    expect(rest).toContain("line 2");

    const denied = await api.request(`${s.base}/deployments/${s.oldDep}/logs`, {
      headers: { cookie: s.outsider.cookie },
    });
    expect(denied.status).toBe(404);
    await db().execute(sql`select 1`);
  });
});
