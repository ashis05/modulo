import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  builds,
  changeRequests,
  databaseLinks,
  databases,
  db,
  deploymentLogLines,
  deployments,
  githubInstallations,
  githubRepos,
  jobs,
  releaseLogLines,
  releaseRuns,
  releaseSnapshots,
} from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import { and, eq, inArray } from "drizzle-orm";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request, type TestUser } from "./helpers";

// The release run list, logs, snapshots, "Undo last migration" and "Restore database".

const rid = () => randomInt(1_000_000, 2_000_000_000);
const hex = (n: number, len = 64) => n.toString(16).padStart(len, "0");

const made: string[] = [];
beforeEach(() => resetRateLimits());
// The platform caps databases, so each test removes the ones it made.
afterEach(async () => {
  if (made.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, made.splice(0)));
});

async function setup(opts: { rollback?: string | null; live?: boolean } = {}) {
  const admin = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const project = await makeProject([
    [admin, "admin"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  const other = await makeProject([[outsider, "owner"]]);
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
  const mkApp = async (project_: { id: string }, slug: string) => {
    const [a] = await db()
      .insert(apps)
      .values({
        projectId: project_.id,
        slug,
        name: slug,
        repoId,
        productionBranch: "main",
        releaseCommand: "npm run migrate",
        rollbackCommand: opts.rollback === undefined ? "npm run migrate:down" : opts.rollback,
      })
      .returning({ id: apps.id });
    if (!a) throw new Error("app insert failed");
    return a.id;
  };
  const slug = `web-${rid()}`;
  const appId = await mkApp(project, slug);
  const slug2 = `api-${rid()}`;
  const app2Id = await mkApp(project, slug2);
  const [b] = await db()
    .insert(builds)
    .values({
      appId,
      commitSha: "a".repeat(40),
      trigger: "push",
      status: "succeeded",
      imageRef: "x",
    })
    .returning({ id: builds.id });
  if (!b) throw new Error("build");
  const [d] = await db()
    .insert(deployments)
    .values({
      appId,
      buildId: b.id,
      trigger: "push",
      status: opts.live === false ? "superseded" : "live",
      imageRef: "x",
      commitSha: "a".repeat(40),
      liveAt: new Date(),
    })
    .returning({ id: deployments.id });
  if (!d) throw new Error("dep");
  if (opts.live !== false)
    await db().update(apps).set({ currentDeploymentId: d.id }).where(eq(apps.id, appId));

  const mkDb = async (projectId: string, name: string) => {
    const [row] = await db()
      .insert(databases)
      .values({
        projectId,
        slug: name,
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
    if (!row) throw new Error("db");
    made.push(row.id);
    return row.id;
  };
  const dbSlug = `pg-${rid()}`;
  const dbId = await mkDb(project.id, dbSlug);
  await db()
    .insert(databaseLinks)
    .values([
      { projectId: project.id, appId, databaseId: dbId, envKey: "DATABASE_URL" },
      { projectId: project.id, appId: app2Id, databaseId: dbId, envKey: "DATABASE_URL" },
    ]);
  const mkSnap = async (aId: string, databaseId: string, projectId: string, status = "ready") => {
    const n = rid();
    const [s] = await db()
      .insert(releaseSnapshots)
      .values({
        databaseId,
        appId: aId,
        projectId,
        kind: "pre_release",
        status,
        ...(status === "ready"
          ? {
              bytes: 1234,
              plainBytes: 5000,
              sha256: hex(n),
              keyId: hex(n, 12),
              pgMajor: 17,
              fileName: `${hex(n, 8)}-0000-0000-0000-${hex(n, 12)}.dump.age`,
            }
          : {}),
      })
      .returning({ id: releaseSnapshots.id });
    if (!s) throw new Error("snap");
    return s.id;
  };
  const snapId = await mkSnap(appId, dbId, project.id);
  const base = `/api/projects/${project.slug}/apps/${slug}`;
  return {
    admin,
    dev,
    viewer,
    outsider,
    project,
    other,
    slug,
    slug2,
    appId,
    app2Id,
    dbId,
    dbSlug,
    snapId,
    deploymentId: d.id,
    base,
    mkSnap,
    mkDb,
    mkApp,
  };
}
type S = Awaited<ReturnType<typeof setup>>;

const jobsOf = async (projectId: string, type: string) =>
  (await db().select().from(jobs).where(eq(jobs.projectId, projectId))).filter(
    (j) => j.type === type,
  );
const auditOf = async (projectId: string, action: string) =>
  db()
    .select()
    .from(auditLog)
    .where(and(eq(auditLog.projectId, projectId), eq(auditLog.action, action)));
const post = (u: TestUser | null, s: S, path: string, body: unknown) =>
  request(u, "POST", `${s.base}${path}`, body);

describe("reading runs, logs and snapshots", () => {
  it("lists runs newest first with pagination, for a viewer", async () => {
    const s = await setup();
    for (let i = 0; i < 3; i++)
      await db()
        .insert(releaseRuns)
        .values({
          appId: s.appId,
          projectId: s.project.id,
          kind: "release",
          deploymentId: s.deploymentId,
          status: "succeeded",
          command: "npm run migrate",
          commitSha: "a".repeat(40),
          exitCode: 0,
          finishedAt: new Date(),
          logFromSeq: 0,
        });
    const r = await request(s.viewer, "GET", `${s.base}/releases?limit=2`);
    expect(r.status).toBe(200);
    const runs = r.json.runs as { id: string; kind: string }[];
    expect(runs).toHaveLength(2);
    expect((runs[0]?.id ?? "") > (runs[1]?.id ?? "")).toBe(true);
    expect(r.json.next).toBe(runs[1]?.id);
    const r2 = await request(s.viewer, "GET", `${s.base}/releases?limit=2&before=${r.json.next}`);
    expect((r2.json.runs as unknown[]).length).toBe(1);
    expect(r2.json.next).toBeNull();
    // Only fixed fields: no output or secret-looking field.
    expect(Object.keys(runs[0] ?? {}).sort()).toEqual(
      [
        "command",
        "commitSha",
        "createdAt",
        "deploymentId",
        "errorCode",
        "exitCode",
        "finishedAt",
        "hasLog",
        "id",
        "kind",
        "requestedByLogin",
        "snapshotId",
        "startedAt",
        "status",
        "viaRequest",
      ].sort(),
    );
  });

  it("answers an outsider 404 and an unknown app 404", async () => {
    const s = await setup();
    expect((await request(s.outsider, "GET", `${s.base}/releases`)).status).toBe(404);
    expect((await request(s.viewer, "GET", `${s.base}-nope/releases`)).status).toBe(404);
    expect((await request(null, "GET", `${s.base}/releases`)).status).toBe(401);
  });

  it("serves a release's log from the deployment log range and an action's own log", async () => {
    const s = await setup();
    await db()
      .insert(deploymentLogLines)
      .values(
        [0, 1, 2, 3, 4].map((seq) => ({
          deploymentId: s.deploymentId,
          seq,
          ts: new Date(),
          line: `line ${seq}`,
        })),
      );
    const [rel] = await db()
      .insert(releaseRuns)
      .values({
        appId: s.appId,
        projectId: s.project.id,
        kind: "release",
        deploymentId: s.deploymentId,
        status: "succeeded",
        command: "x",
        exitCode: 0,
        finishedAt: new Date(),
        logFromSeq: 1,
        logToSeq: 3,
      })
      .returning({ id: releaseRuns.id });
    const l = await request(s.viewer, "GET", `${s.base}/releases/${rel?.id}/log`);
    expect(l.status).toBe(200);
    expect((l.json.lines as { line: string }[]).map((x) => x.line)).toEqual([
      "line 1",
      "line 2",
      "line 3",
    ]);
    expect(l.json.finished).toBe(true);
    const [act] = await db()
      .insert(releaseRuns)
      .values({
        appId: s.appId,
        projectId: s.project.id,
        kind: "rollback_command",
        status: "failed",
        command: "x",
        exitCode: 1,
        finishedAt: new Date(),
      })
      .returning({ id: releaseRuns.id });
    await db()
      .insert(releaseLogLines)
      .values([
        { runId: act?.id ?? "", seq: 0, ts: new Date(), line: "a" },
        { runId: act?.id ?? "", seq: 1, ts: new Date(), line: "b" },
      ]);
    const l2 = await request(s.viewer, "GET", `${s.base}/releases/${act?.id}/log?after=0`);
    expect((l2.json.lines as { line: string }[]).map((x) => x.line)).toEqual(["b"]);
    // Another project's user cannot read it, and a run of another app is not found here.
    expect((await request(s.outsider, "GET", `${s.base}/releases/${act?.id}/log`)).status).toBe(
      404,
    );
    const [foreign] = await db()
      .insert(releaseRuns)
      .values({
        appId: s.app2Id,
        projectId: s.project.id,
        kind: "rollback_command",
        status: "failed",
        command: "x",
        finishedAt: new Date(),
      })
      .returning({ id: releaseRuns.id });
    expect((await request(s.viewer, "GET", `${s.base}/releases/${foreign?.id}`)).status).toBe(404);
  });

  it("lists snapshots as metadata only, with the apps a restore would stop", async () => {
    const s = await setup();
    const r = await request(s.viewer, "GET", `${s.base}/snapshots`);
    expect(r.status).toBe(200);
    const snaps = r.json.snapshots as Record<string, unknown>[];
    expect(snaps).toHaveLength(1);
    const snap = snaps[0] ?? {};
    expect(Object.keys(snap).sort()).toEqual(
      [
        "bytes",
        "createdAt",
        "database",
        "id",
        "kind",
        "linkedApps",
        "pgMajor",
        "releaseRunId",
        "restorable",
        "status",
      ].sort(),
    );
    expect(snap.linkedApps).toEqual([s.slug2, s.slug].sort());
    expect(snap.restorable).toBe(true);
    const text = JSON.stringify(r.json);
    expect(text).not.toMatch(/dump\.age|sha256/);
  });
});

describe("Undo last migration", () => {
  it("refuses a viewer and an outsider", async () => {
    const s = await setup();
    const v = await post(s.viewer, s, "/releases/rollback", { confirmName: s.slug });
    expect(v.status).toBe(403);
    expect((await post(s.outsider, s, "/releases/rollback", { confirmName: s.slug })).status).toBe(
      404,
    );
    expect((await db().select().from(releaseRuns)).filter((r) => r.appId === s.appId)).toHaveLength(
      0,
    );
  });

  it("an admin queues a run and a job directly, and audits it", async () => {
    const s = await setup();
    const r = await post(s.admin, s, "/releases/rollback", { confirmName: s.slug });
    expect(r.status).toBe(202);
    const runId = r.json.runId as string;
    const [run] = await db().select().from(releaseRuns).where(eq(releaseRuns.id, runId));
    expect(run?.kind).toBe("rollback_command");
    expect(run?.status).toBe("queued");
    expect(run?.command).toBe("npm run migrate:down");
    expect(run?.requestedBy).toBe(s.admin.id);
    const j = await jobsOf(s.project.id, "release_rollback");
    expect(j).toHaveLength(1);
    expect(j[0]?.payload).toEqual({ run_id: runId });
    expect(j[0]?.requestedBy).toBe(s.admin.id);
    const a = await auditOf(s.project.id, "release.rollback.request");
    expect(a).toHaveLength(1);
    expect(a[0]?.metadata).toEqual({ runId });
    // A second one while the first is queued: 409, nothing more queued.
    const again = await post(s.admin, s, "/releases/rollback", { confirmName: s.slug });
    expect(again.status).toBe(409);
    expect(again.json.error).toBe("action_in_progress");
    expect(await jobsOf(s.project.id, "release_rollback")).toHaveLength(1);
  });

  it("two admins at once: one 202, one 409", async () => {
    const s = await setup();
    const rs = await Promise.all([
      post(s.admin, s, "/releases/rollback", { confirmName: s.slug }),
      post(s.admin, s, "/releases/rollback", { confirmName: s.slug }),
    ]);
    expect(rs.map((r) => r.status).sort()).toEqual([202, 409]);
    expect(await jobsOf(s.project.id, "release_rollback")).toHaveLength(1);
  });

  it("a developer files a change request and nothing runs", async () => {
    const s = await setup();
    const r = await post(s.dev, s, "/releases/rollback", { confirmName: s.slug });
    expect(r.status).toBe(202);
    expect(r.json.requested).toBe(true);
    const [cr] = await db()
      .select()
      .from(changeRequests)
      .where(eq(changeRequests.id, r.json.changeId as string));
    expect(cr?.kind).toBe("release_rollback");
    expect(cr?.status).toBe("pending");
    expect(cr?.requestedBy).toBe(s.dev.id);
    expect(cr?.releaseSnapshotId).toBeNull();
    expect(await jobsOf(s.project.id, "release_rollback")).toHaveLength(0);
    expect((await db().select().from(releaseRuns)).filter((x) => x.appId === s.appId)).toHaveLength(
      0,
    );
    expect(await auditOf(s.project.id, "change.request")).toHaveLength(1);
    // The same ask again is the same request.
    const again = await post(s.dev, s, "/releases/rollback", { confirmName: s.slug });
    expect(again.status).toBe(202);
    expect(again.json.changeId).toBe(r.json.changeId);
    expect(again.json.created).toBe(false);
    // An admin approves it the way they approve a build: change_apply is queued for the approver.
    const approve = await request(
      s.admin,
      "POST",
      `/api/projects/${s.project.slug}/changes/${r.json.changeId}/approve`,
      { planHash: cr?.planHash, confirmName: s.slug },
    );
    expect(approve.status).toBe(202);
    const ca = await jobsOf(s.project.id, "change_apply");
    expect(ca).toHaveLength(1);
    expect(ca[0]?.requestedBy).toBe(s.admin.id);
    expect(ca[0]?.payload).toEqual({ request_id: cr?.id, plan_hash: cr?.planHash });
    const [after] = await db()
      .select()
      .from(changeRequests)
      .where(eq(changeRequests.id, cr?.id ?? ""));
    expect(after?.status).toBe("applying");
    expect(after?.decidedBy).toBe(s.admin.id);
  });

  it("is refused with the typed name wrong (422), no command, no live deployment, deploy running", async () => {
    const s = await setup();
    const wrong = await post(s.admin, s, "/releases/rollback", { confirmName: "nope" });
    expect(wrong.status).toBe(422);
    expect(wrong.json.error).toBe("wrong_name");
    expect((await post(s.dev, s, "/releases/rollback", { confirmName: "nope" })).status).toBe(422);
    await db().update(apps).set({ rollbackCommand: null }).where(eq(apps.id, s.appId));
    const none = await post(s.admin, s, "/releases/rollback", { confirmName: s.slug });
    expect([none.status, none.json.error]).toEqual([409, "no_rollback_command"]);
    await db().update(apps).set({ rollbackCommand: "x" }).where(eq(apps.id, s.appId));
    await db()
      .insert(deployments)
      .values({
        appId: s.appId,
        buildId: (await db().select().from(builds).where(eq(builds.appId, s.appId)))[0]?.id ?? "",
        trigger: "manual",
        status: "deploying",
        imageRef: "x",
      });
    const busy = await post(s.admin, s, "/releases/rollback", { confirmName: s.slug });
    expect([busy.status, busy.json.error]).toEqual([409, "deploy_in_progress"]);
    expect((await post(s.dev, s, "/releases/rollback", { confirmName: s.slug })).status).toBe(409);
    const s2 = await setup({ live: false });
    const nl = await post(s2.admin, s2, "/releases/rollback", { confirmName: s2.slug });
    expect([nl.status, nl.json.error]).toEqual([409, "not_live"]);
  });
});

describe("Restore database", () => {
  it("an admin queues a restore run naming the snapshot", async () => {
    const s = await setup();
    const r = await post(s.admin, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: s.snapId,
    });
    expect(r.status).toBe(202);
    const [run] = await db()
      .select()
      .from(releaseRuns)
      .where(eq(releaseRuns.id, r.json.runId as string));
    expect(run?.kind).toBe("restore");
    expect(run?.status).toBe("queued");
    expect(run?.snapshotId).toBe(s.snapId);
    expect(run?.command).toBeNull();
    const j = await jobsOf(s.project.id, "release_restore");
    expect(j[0]?.payload).toEqual({ run_id: r.json.runId });
    expect(j[0]?.requestedBy).toBe(s.admin.id);
    expect(await auditOf(s.project.id, "release.restore.request")).toHaveLength(1);
    // An undo while the restore is queued is refused too.
    const undo = await post(s.admin, s, "/releases/rollback", { confirmName: s.slug });
    expect(undo.status).toBe(409);
  });

  it("a developer files a request that names the snapshot; a second snapshot is refused", async () => {
    const s = await setup();
    const r = await post(s.dev, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: s.snapId,
    });
    expect(r.status).toBe(202);
    const [cr] = await db()
      .select()
      .from(changeRequests)
      .where(eq(changeRequests.id, r.json.changeId as string));
    expect(cr?.kind).toBe("release_restore");
    expect(cr?.releaseSnapshotId).toBe(s.snapId);
    expect(await jobsOf(s.project.id, "release_restore")).toHaveLength(0);
    const other = await s.mkSnap(s.appId, s.dbId, s.project.id);
    const second = await post(s.dev, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: other,
    });
    expect([second.status, second.json.error]).toEqual([409, "request_pending"]);
    // Viewers are refused.
    const v = await post(s.viewer, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: s.snapId,
    });
    expect(v.status).toBe(403);
  });

  it("refuses a snapshot of another app, of another project, an unlinked database, and one that is gone", async () => {
    const s = await setup();
    // Another app's snapshot (same project, same database).
    const foreign = await s.mkSnap(s.app2Id, s.dbId, s.project.id);
    const f = await post(s.admin, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: foreign,
    });
    expect([f.status, f.json.error]).toEqual([404, "not_found"]);
    // A snapshot in a project the caller is not in.
    const o = await setup();
    const g = await post(s.admin, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: o.snapId,
    });
    expect(g.status).toBe(404);
    // A snapshot of a database no longer linked to this app.
    const db2 = await s.mkDb(s.project.id, `pg2-${rid()}`);
    const unlinked = await s.mkSnap(s.appId, db2, s.project.id);
    const u = await post(s.admin, s, "/releases/restore", {
      confirmName: s.slug,
      snapshotId: unlinked,
    });
    expect([u.status, u.json.error]).toEqual([409, "database_not_linked"]);
    // Failed or pruned snapshots are not restorable.
    const bad = await s.mkSnap(s.appId, s.dbId, s.project.id, "failed");
    const b = await post(s.admin, s, "/releases/restore", { confirmName: s.slug, snapshotId: bad });
    expect([b.status, b.json.error]).toEqual([409, "snapshot_gone"]);
    // The typed name.
    const w = await post(s.admin, s, "/releases/restore", {
      confirmName: "x",
      snapshotId: s.snapId,
    });
    expect(w.status).toBe(422);
    expect((await db().select().from(releaseRuns)).filter((x) => x.appId === s.appId)).toHaveLength(
      0,
    );
    // A bad id is an input error.
    expect(
      (await post(s.admin, s, "/releases/restore", { confirmName: s.slug, snapshotId: "nope" }))
        .status,
    ).toBe(400);
  });

  it("the state route shows the action running and waiting requests", async () => {
    const s = await setup();
    const empty = await request(s.viewer, "GET", `${s.base}/release-state`);
    expect(empty.status).toBe(200);
    expect(empty.json.action).toBeNull();
    expect(empty.json.hasLive).toBe(true);
    expect(empty.json.databases).toEqual([s.dbSlug]);
    await post(s.dev, s, "/releases/rollback", { confirmName: s.slug });
    await post(s.admin, s, "/releases/restore", { confirmName: s.slug, snapshotId: s.snapId });
    const st = await request(s.viewer, "GET", `${s.base}/release-state`);
    expect((st.json.action as { kind: string }).kind).toBe("restore");
    expect(st.json.pendingRequests).toHaveLength(1);
  });
});

describe("project migrations page", () => {
  it("shows every app's latest run and action to a viewer, and 404 to an outsider", async () => {
    const s = await setup();
    await post(s.admin, s, "/releases/rollback", { confirmName: s.slug });
    const r = await request(s.viewer, "GET", `/api/projects/${s.project.slug}/migrations`);
    expect(r.status).toBe(200);
    const list = r.json.apps as {
      slug: string;
      latestRun: { kind: string } | null;
      action: { kind: string } | null;
    }[];
    expect(list).toHaveLength(2);
    const web = list.find((a) => a.slug === s.slug);
    expect(web?.latestRun?.kind).toBe("rollback_command");
    expect(web?.action?.kind).toBe("rollback_command");
    expect(list.find((a) => a.slug === s.slug2)?.latestRun).toBeNull();
    expect(
      (await request(s.outsider, "GET", `/api/projects/${s.project.slug}/migrations`)).status,
    ).toBe(404);
  });
});

// Release safety checks: stale requests, approve re-checks, typed name, lock, limits.
describe("approving a waiting undo or restore", () => {
  const file = async (s: S, kind: "restore" | "rollback") => {
    const r =
      kind === "restore"
        ? await post(s.dev, s, "/releases/restore", { confirmName: s.slug, snapshotId: s.snapId })
        : await post(s.dev, s, "/releases/rollback", { confirmName: s.slug });
    expect(r.status).toBe(202);
    const id = r.json.changeId as string;
    const [cr] = await db().select().from(changeRequests).where(eq(changeRequests.id, id));
    return { id, hash: cr?.planHash as string };
  };
  const approve = (s: S, c: { id: string; hash: string }, confirmName?: string) =>
    request(s.admin, "POST", `/api/projects/${s.project.slug}/changes/${c.id}/approve`, {
      planHash: c.hash,
      ...(confirmName === undefined ? {} : { confirmName }),
    });

  it("needs the typed app name, checked on the server", async () => {
    const s = await setup();
    const c = await file(s, "rollback");
    const none = await approve(s, c);
    expect([none.status, none.json.error]).toEqual([422, "wrong_name"]);
    const wrong = await approve(s, c, "nope");
    expect([wrong.status, wrong.json.error]).toEqual([422, "wrong_name"]);
    const ok = await approve(s, c, s.slug);
    expect(ok.status).toBe(202);
  });

  it("closes a request older than 24 hours as superseded", async () => {
    const s = await setup();
    const c = await file(s, "restore");
    await db()
      .update(changeRequests)
      .set({ createdAt: new Date(Date.now() - 25 * 3600_000) })
      .where(eq(changeRequests.id, c.id));
    const r = await approve(s, c, s.slug);
    expect([r.status, r.json.error, r.json.reason]).toEqual([409, "request_stale", "expired"]);
    const [cr] = await db().select().from(changeRequests).where(eq(changeRequests.id, c.id));
    expect(cr?.status).toBe("superseded");
    expect(await jobsOf(s.project.id, "change_apply")).toHaveLength(0);
    const view = await request(s.admin, "GET", `/api/projects/${s.project.slug}/changes/${c.id}`);
    expect(view.status).toBe(200);
  });

  it("refuses when the snapshot is gone, the app is deleting or the database is unlinked", async () => {
    const s = await setup();
    const c = await file(s, "restore");
    await db()
      .update(releaseSnapshots)
      .set({ status: "failed" })
      .where(eq(releaseSnapshots.id, s.snapId));
    const gone = await approve(s, c, s.slug);
    expect([gone.status, gone.json.error]).toEqual([409, "snapshot_gone"]);
    await db()
      .update(releaseSnapshots)
      .set({ status: "ready" })
      .where(eq(releaseSnapshots.id, s.snapId));
    await db().delete(databaseLinks).where(eq(databaseLinks.appId, s.appId));
    const unlinked = await approve(s, c, s.slug);
    expect([unlinked.status, unlinked.json.error]).toEqual([409, "database_not_linked"]);
    // Still waiting: a refusal closes nothing.
    const [cr] = await db().select().from(changeRequests).where(eq(changeRequests.id, c.id));
    expect(cr?.status).toBe("pending");
  });

  it("refuses when a deploy is running or the rollback command was removed", async () => {
    const s = await setup();
    const c = await file(s, "rollback");
    await db().update(apps).set({ rollbackCommand: null }).where(eq(apps.id, s.appId));
    const removed = await approve(s, c, s.slug);
    expect([removed.status, removed.json.error]).toEqual([409, "no_rollback_command"]);
    await db()
      .update(apps)
      .set({ rollbackCommand: "npm run migrate:down" })
      .where(eq(apps.id, s.appId));
    const [dep] = await db().select().from(deployments).where(eq(deployments.appId, s.appId));
    await db()
      .insert(deployments)
      .values({
        appId: s.appId,
        buildId: dep?.buildId as string,
        trigger: "manual",
        status: "deploying",
        imageRef: "x",
      });
    const running = await approve(s, c, s.slug);
    expect([running.status, running.json.error]).toEqual([409, "deploy_in_progress"]);
  });

  it("queuing a build or redeploy still works, and is refused while an action is active", async () => {
    const s = await setup();
    const redeploy = await request(s.admin, "POST", `${s.base}/deployments`, {
      action: "redeploy",
    });
    expect(redeploy.status).toBe(201);
    // A running action blocks a direct deploy.
    const s2 = await setup();
    await db().insert(releaseRuns).values({
      appId: s2.appId,
      projectId: s2.project.id,
      kind: "restore",
      status: "running",
      snapshotId: s2.snapId,
    });
    const blocked = await request(s2.admin, "POST", `${s2.base}/deployments`, {
      action: "redeploy",
    });
    expect([blocked.status, blocked.json.error]).toEqual([409, "action_in_progress"]);
  });

  it("does not trip the poll rate limits on normal use", async () => {
    const s = await setup();
    for (let i = 0; i < 100; i++) {
      const a = await request(s.viewer, "GET", `${s.base}/releases?limit=5`);
      expect(a.status).toBe(200);
    }
    for (let i = 0; i < 100; i++) {
      const a = await request(s.viewer, "GET", `${s.base}/snapshots`);
      expect(a.status).toBe(200);
    }
  });
});

describe("shell command text", () => {
  it("rejects line separators and bidi marks, accepts a plain command", async () => {
    const s = await setup();
    const patch = (cmd: string) => request(s.admin, "PATCH", s.base, { releaseCommand: cmd });
    for (const ch of [
      "\u2028",
      "\u2029",
      "\u200e",
      "\u200f",
      "\u202a",
      "\u202e",
      "\u2066",
      "\u2069",
    ]) {
      const r = await patch(`echo a${ch}b`);
      expect(r.status).toBe(400);
    }
    expect((await patch("echo a b")).status).toBe(200);
  });
});
