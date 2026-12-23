import { agentHeartbeats, auditLog, databases, db, jobs, platformStats } from "@server/db";
import { and, eq, inArray } from "drizzle-orm";
import { afterAll, beforeEach, describe, expect, it } from "vitest";
import type { PlatformOverview } from "../../src/shared/platform";
import { makeProject, makeUser, request, tag } from "./helpers";

const GB = 1024 ** 3;
const ago = (s: number) => new Date(Date.now() - s * 1000);
const get = async (u: Parameters<typeof request>[0]) => {
  const res = await request(u, "GET", "/api/admin/platform");
  return { status: res.status, body: res.json as unknown as PlatformOverview };
};

async function setStats(over: Partial<typeof platformStats.$inferInsert> = {}) {
  const row = {
    id: 1,
    sampledAt: new Date(),
    diskTotalBytes: 100 * GB,
    diskFreeBytes: 40 * GB,
    imagesBytes: 20 * GB,
    buildCacheBytes: 7 * GB,
    volumesBytes: 5 * GB,
    hostMemTotalBytes: 16 * GB,
    hostMemAvailBytes: 12 * GB,
    cpuBusyPct: "22.50",
    load1: "0.75",
    sourceErrors: [],
    ...over,
  };
  await db().delete(platformStats);
  await db().insert(platformStats).values(row);
}

const madeJobs: number[] = [];
const madeDbs: string[] = [];
const madeBeats: string[] = [];

beforeEach(async () => {
  await db().delete(platformStats);
  await db().delete(jobs).where(eq(jobs.type, "prune_build_cache"));
});

afterAll(async () => {
  await db().delete(platformStats);
  await db().delete(jobs).where(eq(jobs.type, "prune_build_cache"));
  if (madeJobs.length) await db().delete(jobs).where(inArray(jobs.id, madeJobs));
  if (madeDbs.length) await db().delete(databases).where(inArray(databases.id, madeDbs));
  if (madeBeats.length)
    await db().delete(agentHeartbeats).where(inArray(agentHeartbeats.agentId, madeBeats));
});

describe("GET /api/admin/platform", () => {
  it("refuses everyone who is not a platform admin, a project owner too", async () => {
    const owner = await makeUser();
    const stranger = await makeUser();
    await makeProject([[owner, "owner"]]);
    for (const u of [owner, stranger]) {
      expect((await request(u, "GET", "/api/admin/platform")).status).toBe(403);
      expect((await request(u, "POST", "/api/admin/platform/prune")).status).toBe(403);
    }
    expect((await request(null, "GET", "/api/admin/platform")).status).toBe(401);
    expect(await db().select().from(jobs).where(eq(jobs.type, "prune_build_cache"))).toHaveLength(
      0,
    );
  });

  it("answers with no sample yet: nothing invented", async () => {
    const admin = await makeUser({ admin: true });
    const { status, body } = await get(admin);
    expect(status).toBe(200);
    expect(body.stats).toBeNull();
  });

  it("returns the split, adds up, and marks a fresh sample not stale", async () => {
    const admin = await makeUser({ admin: true });
    await setStats();
    const { body } = await get(admin);
    const s = body.stats;
    expect(s?.stale).toBe(false);
    const d = s?.disk;
    expect(d?.usedBytes).toBe(60 * GB);
    const sum = (d?.segments ?? []).reduce((a, x) => a + (x.bytes ?? 0), 0);
    expect(sum + (d?.freeBytes ?? 0)).toBe(d?.totalBytes);
    expect(d?.segments.find((x) => x.key === "other")?.bytes).toBeGreaterThanOrEqual(0);
    expect(s?.cpuBusyPct).toBe(22.5);
    expect(s?.hostMemAvailBytes).toBe(12 * GB);
  });

  it("marks a sample older than 15 minutes stale", async () => {
    const admin = await makeUser({ admin: true });
    await setStats({ sampledAt: ago(16 * 60) });
    expect((await get(admin)).body.stats?.stale).toBe(true);
    await setStats({ sampledAt: ago(14 * 60) });
    expect((await get(admin)).body.stats?.stale).toBe(false);
  });

  it("keeps a missing source null, never 0", async () => {
    const admin = await makeUser({ admin: true });
    await setStats({
      diskTotalBytes: null,
      diskFreeBytes: null,
      hostMemTotalBytes: null,
      hostMemAvailBytes: null,
      cpuBusyPct: null,
      load1: null,
      imagesBytes: null,
      buildCacheBytes: null,
      volumesBytes: null,
      sourceErrors: ["prometheus_not_configured", "docker_unavailable"],
    });
    const s = (await get(admin)).body.stats;
    expect(s?.cpuBusyPct).toBeNull();
    expect(s?.load1).toBeNull();
    expect(s?.hostMemTotalBytes).toBeNull();
    expect(s?.disk.totalBytes).toBeNull();
    expect(s?.disk.usedPct).toBeNull();
    expect(s?.disk.segments.every((x) => x.bytes === null)).toBe(true);
    expect(s?.sourceErrors).toEqual(["prometheus_not_configured", "docker_unavailable"]);
  });

  it("reports the agent as healthy under 60 s of silence and down after", async () => {
    const admin = await makeUser({ admin: true });
    const id = `agent-${tag()}`;
    madeBeats.push(id);
    // The newest heartbeat is the one that counts, so push every other one back.
    await db()
      .update(agentHeartbeats)
      .set({ lastSeenAt: ago(3600) });
    await db()
      .insert(agentHeartbeats)
      .values({ agentId: id, version: "9.9.9", lastSeenAt: ago(5) });
    expect((await get(admin)).body.agent).toMatchObject({ agentId: id, healthy: true });
    await db()
      .update(agentHeartbeats)
      .set({ lastSeenAt: ago(90) })
      .where(eq(agentHeartbeats.agentId, id));
    const down = (await get(admin)).body.agent;
    expect(down?.healthy).toBe(false);
    expect(down?.silentSeconds).toBeGreaterThanOrEqual(90);
  });

  it("counts the queue by type and gives the oldest waiting age", async () => {
    const admin = await makeUser({ admin: true });
    const base = await get(admin);
    const rows = await db()
      .insert(jobs)
      .values([
        { type: "build", status: "queued", createdAt: ago(120) },
        { type: "build", status: "queued", createdAt: ago(30) },
        { type: "build", status: "running", createdAt: ago(60) },
      ])
      .returning({ id: jobs.id });
    madeJobs.push(...rows.map((r) => r.id));
    const q = (await get(admin)).body.queue;
    const was = base.body.queue.byType.find((t) => t.type === "build");
    const now = q.byType.find((t) => t.type === "build");
    expect(now?.queued).toBe((was?.queued ?? 0) + 2);
    expect(now?.running).toBe((was?.running ?? 0) + 1);
    expect(now?.oldestQueuedSeconds).toBeGreaterThanOrEqual(119);
    expect(q.queued).toBe(base.body.queue.queued + 2);
    expect(q.jobs.length).toBeLessThanOrEqual(20);
  });

  it("sums database volumes against the 10 GB budget", async () => {
    const admin = await makeUser({ admin: true });
    const owner = await makeUser();
    const project = await makeProject([[owner, "owner"]]);
    const before = (await get(admin)).body.databases;
    const rows = await db()
      .insert(databases)
      .values({
        projectId: project.id,
        slug: `d${tag()}`,
        kind: "postgres",
        version: "18",
        memoryMb: 64,
        cpuMillis: 100,
        diskQuotaMb: 128,
        volumeBytes: 3 * GB,
        volumeAt: new Date(),
      })
      .returning({ id: databases.id });
    madeDbs.push(...rows.map((r) => r.id));
    const after = (await get(admin)).body.databases;
    expect(after.volumeBytes).toBe((before.volumeBytes ?? 0) + 3 * GB);
    expect(after.budgetBytes).toBe(10240 * 1024 * 1024);
    expect(after.measured).toBe(before.measured + 1);
  });
});

describe("POST /api/admin/platform/prune", () => {
  it("queues the existing prune job once, audits it, and refuses a second", async () => {
    const admin = await makeUser({ admin: true });
    const first = await request(admin, "POST", "/api/admin/platform/prune");
    expect(first.status).toBe(202);
    const queued = await db().select().from(jobs).where(eq(jobs.type, "prune_build_cache"));
    expect(queued).toHaveLength(1);
    expect(queued[0]?.status).toBe("queued");
    // The agent re-checks this person before it runs.
    expect(queued[0]?.requestedBy).toBe(admin.id);
    const audit = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, admin.id), eq(auditLog.action, "platform.prune_requested")));
    expect(audit).toHaveLength(1);

    // Spam: a second and third call, from the same or another admin, change nothing.
    const other = await makeUser({ admin: true });
    for (const u of [admin, other]) {
      const again = await request(u, "POST", "/api/admin/platform/prune");
      expect(again.status).toBe(409);
      expect(again.json.error).toBe("prune_running");
    }
    expect(await db().select().from(jobs).where(eq(jobs.type, "prune_build_cache"))).toHaveLength(
      1,
    );
  });

  it("refuses again soon after a finished run, then allows it later", async () => {
    const admin = await makeUser({ admin: true });
    await db()
      .insert(jobs)
      .values({
        type: "prune_build_cache",
        status: "succeeded",
        createdAt: ago(30),
        requestedBy: admin.id,
      });
    const soon = await request(admin, "POST", "/api/admin/platform/prune");
    expect(soon.status).toBe(409);
    expect(soon.json.error).toBe("prune_too_soon");
    await db().delete(jobs).where(eq(jobs.type, "prune_build_cache"));
    await db()
      .insert(jobs)
      .values({
        type: "prune_build_cache",
        status: "succeeded",
        createdAt: ago(600),
        requestedBy: admin.id,
      });
    expect((await request(admin, "POST", "/api/admin/platform/prune")).status).toBe(202);
  });

  it("sends nothing but ids and counts to the audit log", async () => {
    const admin = await makeUser({ admin: true });
    await request(admin, "POST", "/api/admin/platform/prune");
    const [row] = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.actorId, admin.id), eq(auditLog.action, "platform.prune_requested")));
    expect(Object.keys((row?.metadata ?? {}) as object)).toEqual(["jobId"]);
  });
});

describe("GET /api/projects/:slug/agent-health", () => {
  it("tells a member only whether the heartbeat is fresh", async () => {
    const viewer = await makeUser();
    const outsider = await makeUser();
    const project = await makeProject([[viewer, "viewer"]]);
    await db()
      .update(agentHeartbeats)
      .set({ lastSeenAt: ago(3600) });
    const id = `agent-${tag()}`;
    madeBeats.push(id);
    await db()
      .insert(agentHeartbeats)
      .values({ agentId: id, version: "1", lastSeenAt: new Date() });
    const res = await request(viewer, "GET", `/api/projects/${project.slug}/agent-health`);
    expect(res.status).toBe(200);
    expect(res.json).toEqual({ online: true });
    expect(
      (await request(outsider, "GET", `/api/projects/${project.slug}/agent-health`)).status,
    ).toBe(404);
  });
});
