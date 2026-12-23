import { randomInt } from "node:crypto";
import { apps, auditLog, builds, db, githubInstallations, githubRepos, jobs } from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import { and, eq } from "drizzle-orm";
import { beforeEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

// Stopping a build. The panel only writes the request; a running build
// is ended by the agent, a queued one is cancelled here so it never starts.

const rid = () => randomInt(1_000_000, 2_000_000_000);
const sha = (n: number) => n.toString(16).padStart(40, "0");

beforeEach(() => resetRateLimits());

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
  const other = await makeProject([[owner, "owner"]]);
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
  const mk = async (projectId: string) => {
    const slug = `app-${rid()}`;
    const [a] = await db()
      .insert(apps)
      .values({ projectId, slug, name: "Web", repoId, productionBranch: "main" })
      .returning({ id: apps.id });
    if (!a) throw new Error("app insert failed");
    return { id: a.id, slug };
  };
  const app = await mk(project.id);
  const otherApp = await mk(other.id);
  const build = async (appId: string, status: "queued" | "running" | "succeeded", n = 1) => {
    const [b] = await db()
      .insert(builds)
      .values({
        appId,
        commitSha: sha(n),
        trigger: "manual",
        status,
        startedAt: status === "queued" ? null : new Date(),
        finishedAt: status === "succeeded" ? new Date() : null,
      })
      .returning({ id: builds.id });
    if (!b) throw new Error("build insert failed");
    return b.id;
  };
  const url = (slug: string, appSlug: string, id: string) =>
    `/api/projects/${slug}/apps/${appSlug}/builds/${id}/cancel`;
  const row = async (id: string) => {
    const [r] = await db().select().from(builds).where(eq(builds.id, id));
    if (!r) throw new Error("no build");
    return r;
  };
  return {
    owner,
    admin,
    dev,
    viewer,
    outsider,
    platformAdmin,
    project,
    other,
    app,
    otherApp,
    build,
    url,
    row,
  };
}

describe("POST .../builds/:id/cancel", () => {
  it("permission matrix: approvers may, members and below may not", async () => {
    const s = await setup();
    const id = await s.build(s.app.id, "running");
    const u = s.url(s.project.slug, s.app.slug, id);
    expect((await request(s.viewer, "POST", u)).status).toBe(403);
    expect((await request(s.dev, "POST", u)).status).toBe(403);
    expect((await request(s.outsider, "POST", u)).status).toBe(404);
    expect((await request(null, "POST", u)).status).toBe(401);
    expect((await s.row(id)).cancelRequestedAt).toBeNull();
    expect((await request(s.admin, "POST", u)).status).toBe(200);
    for (const who of [s.owner, s.platformAdmin]) {
      const other = await s.build(s.app.id, "running", 2);
      const r = await request(who, "POST", s.url(s.project.slug, s.app.slug, other));
      expect(r.status).toBe(200);
    }
  });

  it("a queued build is cancelled right away and never starts", async () => {
    const s = await setup();
    const id = await s.build(s.app.id, "queued");
    const r = await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, id));
    expect(r.status).toBe(200);
    expect(r.json).toEqual({ id, stopping: false });
    const b = await s.row(id);
    expect(b.status).toBe("cancelled");
    expect(b.finishedAt).not.toBeNull();
    expect(b.cancelRequestedAt).not.toBeNull();
    expect(b.cancelRequestedBy).toBe(s.admin.id);
  });

  it("a running build only gets the request; the agent does the rest", async () => {
    const s = await setup();
    const id = await s.build(s.app.id, "running");
    const r = await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, id));
    expect(r.status).toBe(200);
    expect(r.json).toEqual({ id, stopping: true });
    const b = await s.row(id);
    expect(b.status).toBe("running");
    expect(b.finishedAt).toBeNull();
    expect(b.cancelRequestedAt).not.toBeNull();
    // The list says a stop was requested.
    const list = await request(
      s.admin,
      "GET",
      `/api/projects/${s.project.slug}/apps/${s.app.slug}/builds`,
    );
    const item = (list.json.builds as Array<{ id: string; cancelRequested: boolean }>).find(
      (x) => x.id === id,
    );
    expect(item?.cancelRequested).toBe(true);
    // No Docker, no job: only the row changed.
    const j = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    expect(j).toHaveLength(0);
  });

  it("repeating is a success and changes nothing", async () => {
    const s = await setup();
    const id = await s.build(s.app.id, "running");
    const u = s.url(s.project.slug, s.app.slug, id);
    expect((await request(s.admin, "POST", u)).status).toBe(200);
    const first = await s.row(id);
    expect((await request(s.owner, "POST", u)).status).toBe(200);
    const second = await s.row(id);
    expect(second.cancelRequestedAt).toEqual(first.cancelRequestedAt);
    expect(second.cancelRequestedBy).toBe(s.admin.id);
    const q = await s.build(s.app.id, "queued", 3);
    const uq = s.url(s.project.slug, s.app.slug, q);
    expect((await request(s.admin, "POST", uq)).status).toBe(200);
    expect((await request(s.admin, "POST", uq)).status).toBe(409); // now cancelled: finished
    const audits = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.projectId, s.project.id), eq(auditLog.action, "build.cancel")));
    expect(audits).toHaveLength(2); // one per build; repeats are not audited again
  });

  it("a finished build answers 409 not_running", async () => {
    const s = await setup();
    const id = await s.build(s.app.id, "succeeded");
    const r = await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, id));
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("not_running");
    expect((await s.row(id)).cancelRequestedAt).toBeNull();
  });

  it("another project's build, or an unknown app or bad id, is a 404 or 400", async () => {
    const s = await setup();
    const theirs = await s.build(s.otherApp.id, "running");
    // Their id under my app and project.
    expect((await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, theirs))).status).toBe(
      404,
    );
    // Their app slug in my project.
    expect(
      (await request(s.admin, "POST", s.url(s.project.slug, s.otherApp.slug, theirs))).status,
    ).toBe(404);
    expect((await s.row(theirs)).cancelRequestedAt).toBeNull();
    expect(
      (await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, "not-a-uuid"))).status,
    ).toBe(400);
  });

  it("is rate limited", async () => {
    const s = await setup();
    let last = 0;
    for (let i = 0; i < 31; i++) {
      const id = await s.build(s.app.id, "queued", i + 10);
      last = (await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, id))).status;
    }
    expect(last).toBe(429);
  });

  it("the database refuses to queue or succeed a build with a stop request", async () => {
    const s = await setup();
    const id = await s.build(s.app.id, "running");
    await request(s.admin, "POST", s.url(s.project.slug, s.app.slug, id));
    await expect(
      db().update(builds).set({ status: "queued" }).where(eq(builds.id, id)),
    ).rejects.toThrow();
    await expect(
      db().update(builds).set({ status: "succeeded" }).where(eq(builds.id, id)),
    ).rejects.toThrow();
  });
});
