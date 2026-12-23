import { and, desc, eq, inArray, sql } from "drizzle-orm";
import { Hono } from "hono";
import {
  AGENT_HEALTHY_SECONDS,
  DB_VOLUME_BUDGET_BYTES,
  diskSplit,
  type PlatformOverview,
  STATS_STALE_SECONDS,
} from "../../shared/platform";
import { audit } from "../audit";
import { agentHeartbeats, databases, db, jobs, platformStats, projects } from "../db";
import { type Env, requireCan, requirePlatformAdmin } from "../middleware";
import { ApiError } from "../rules";

// The prune job the scheduler already queues once a day. A manual run is the
// same job type, but a manual run carries the requesting user so the agent
// re-checks they are still a platform admin. The scheduler has no requester.
const PRUNE_JOB = "prune_build_cache";
// One manual prune at a time, and not again within this many seconds of the last.
const PRUNE_COOLDOWN_SECONDS = 120;

const n = (v: number | string | null): number | null => (v == null ? null : Number(v));

async function overview(): Promise<PlatformOverview> {
  const d = db();
  const [[stats], [beat], counts, queued, [vols]] = await Promise.all([
    d.select().from(platformStats).where(eq(platformStats.id, 1)),
    d.select().from(agentHeartbeats).orderBy(desc(agentHeartbeats.lastSeenAt)).limit(1),
    d
      .select({
        type: jobs.type,
        status: jobs.status,
        count: sql<number>`count(*)::int`,
        oldest: sql<number | null>`extract(epoch from now() - min(${jobs.createdAt}))::float8`,
      })
      .from(jobs)
      .where(inArray(jobs.status, ["queued", "running"]))
      .groupBy(jobs.type, jobs.status),
    d
      .select({
        id: jobs.id,
        type: jobs.type,
        status: jobs.status,
        createdAt: jobs.createdAt,
        project: projects.slug,
      })
      .from(jobs)
      .leftJoin(projects, eq(projects.id, jobs.projectId))
      .where(inArray(jobs.status, ["queued", "running"]))
      .orderBy(jobs.createdAt, jobs.id)
      .limit(20),
    d
      .select({
        count: sql<number>`count(*)::int`,
        measured: sql<number>`count(${databases.volumeBytes})::int`,
        bytes: sql<string | null>`sum(${databases.volumeBytes})`,
      })
      .from(databases),
  ]);
  const now = new Date();

  const byType = new Map<string, PlatformOverview["queue"]["byType"][number]>();
  for (const r of counts) {
    const row = byType.get(r.type) ?? {
      type: r.type,
      queued: 0,
      running: 0,
      oldestQueuedSeconds: null,
    };
    if (r.status === "queued") {
      row.queued = r.count;
      row.oldestQueuedSeconds = r.oldest == null ? null : Math.max(0, Math.round(r.oldest));
    } else row.running = r.count;
    byType.set(r.type, row);
  }
  const types = [...byType.values()].sort((a, b) => a.type.localeCompare(b.type));
  const oldest = types.reduce<number | null>(
    (m, t) =>
      t.oldestQueuedSeconds == null
        ? m
        : m == null
          ? t.oldestQueuedSeconds
          : Math.max(m, t.oldestQueuedSeconds),
    null,
  );

  const dbBytes = vols && vols.measured > 0 ? Number(vols.bytes) : null;
  const sampledAgo = stats ? (now.getTime() - stats.sampledAt.getTime()) / 1000 : 0;
  const silent = beat
    ? Math.max(0, Math.round((now.getTime() - beat.lastSeenAt.getTime()) / 1000))
    : 0;

  return {
    now: now.toISOString(),
    stats: stats
      ? {
          sampledAt: stats.sampledAt.toISOString(),
          stale: sampledAgo > STATS_STALE_SECONDS,
          sourceErrors: stats.sourceErrors.filter(Boolean),
          hostMemTotalBytes: stats.hostMemTotalBytes,
          hostMemAvailBytes: stats.hostMemAvailBytes,
          cpuBusyPct: n(stats.cpuBusyPct),
          load1: n(stats.load1),
          disk: diskSplit({
            totalBytes: stats.diskTotalBytes,
            freeBytes: stats.diskFreeBytes,
            imagesBytes: stats.imagesBytes,
            buildCacheBytes: stats.buildCacheBytes,
            volumesBytes: stats.volumesBytes,
            databaseVolumeBytes: dbBytes,
          }),
        }
      : null,
    agent: beat
      ? {
          agentId: beat.agentId,
          version: beat.version,
          startedAt: beat.startedAt.toISOString(),
          lastSeenAt: beat.lastSeenAt.toISOString(),
          runningBuilds: beat.runningBuilds,
          healthy: silent < AGENT_HEALTHY_SECONDS,
          silentSeconds: silent,
        }
      : null,
    queue: {
      queued: types.reduce((a, t) => a + t.queued, 0),
      running: types.reduce((a, t) => a + t.running, 0),
      oldestQueuedSeconds: oldest,
      byType: types,
      jobs: queued.map((j) => ({
        id: j.id,
        type: j.type,
        status: j.status as "queued" | "running",
        createdAt: j.createdAt.toISOString(),
        project: j.project,
      })),
    },
    databases: {
      count: vols?.count ?? 0,
      measured: vols?.measured ?? 0,
      volumeBytes: dbBytes,
      budgetBytes: DB_VOLUME_BUDGET_BYTES,
    },
  };
}

export const platformRoutes = new Hono<Env>()
  .get("/admin/platform", requirePlatformAdmin(), async (c) => c.json(await overview()))
  // Queue the existing prune job (see PRUNE_JOB). Refused while one is queued or
  // running and for two minutes after the last manual run, so it cannot be spammed.
  .post("/admin/platform/prune", requirePlatformAdmin(), async (c) => {
    const user = c.get("user");
    const jobId = await db().transaction(async (tx) => {
      // One at a time across panel replicas and double clicks.
      await tx.execute(sql`select pg_advisory_xact_lock(hashtext('platform_prune'))`);
      const [busy] = await tx
        .select({ id: jobs.id })
        .from(jobs)
        .where(and(eq(jobs.type, PRUNE_JOB), inArray(jobs.status, ["queued", "running"])))
        .limit(1);
      if (busy) throw new ApiError(409, "prune_running");
      const [recent] = await tx
        .select({ id: jobs.id })
        .from(jobs)
        .where(
          and(
            eq(jobs.type, PRUNE_JOB),
            sql`${jobs.requestedBy} is not null`,
            sql`${jobs.createdAt} > now() - make_interval(secs => ${PRUNE_COOLDOWN_SECONDS})`,
          ),
        )
        .limit(1);
      if (recent) throw new ApiError(409, "prune_too_soon");
      const [row] = await tx
        .insert(jobs)
        .values({ type: PRUNE_JOB, payload: {}, requestedBy: user.id })
        .returning({ id: jobs.id });
      if (!row) throw new Error("prune job insert failed");
      await audit(tx, {
        actorId: user.id,
        action: "platform.prune_requested",
        target: PRUNE_JOB,
        metadata: { jobId: row.id },
      });
      return row.id;
    });
    return c.json({ ok: true as const, jobId }, 202);
  })
  // For the live Logs page: is the agent heartbeat fresh? Nothing else leaves.
  .get("/projects/:slug/agent-health", requireCan("project.view"), async (c) => {
    const [beat] = await db()
      .select({ lastSeenAt: agentHeartbeats.lastSeenAt })
      .from(agentHeartbeats)
      .orderBy(desc(agentHeartbeats.lastSeenAt))
      .limit(1);
    const online = !!beat && Date.now() - beat.lastSeenAt.getTime() < AGENT_HEALTHY_SECONDS * 1000;
    return c.json({ online });
  });
