// Platform overview: the disk split and the thresholds, shared by the API (which
// computes it) and the tests. Pure: no database, no clock.

/** A heartbeat older than this means the agent is down. */
export const AGENT_HEALTHY_SECONDS = 60;
/** platform_stats older than this is stale (the agent samples every 5 minutes). */
export const STATS_STALE_SECONDS = 15 * 60;
/** Disk banners. */
export const DISK_WARN_PCT = 85;
export const DISK_CRITICAL_PCT = 95;
/** The platform budget for database volumes (migration 00005: 10240 MB of quota). */
export const DB_VOLUME_BUDGET_BYTES = 10240 * 1024 * 1024;

export type DiskSegmentKey = "images" | "buildCache" | "databaseVolumes" | "otherVolumes" | "other";

export type DiskSegment = { key: DiskSegmentKey; bytes: number | null };

export type DiskSplit = {
  totalBytes: number | null;
  freeBytes: number | null;
  usedBytes: number | null;
  /** Used share of the disk, 0 to 100, one decimal. Null when the disk is unknown. */
  usedPct: number | null;
  /** Always the same five segments in the same order. A null is unknown, never 0. */
  segments: DiskSegment[];
  /** True when Docker's numbers overlapped the used space and were scaled down to fit. */
  scaled: boolean;
};

export type DiskInput = {
  totalBytes: number | null;
  freeBytes: number | null;
  imagesBytes: number | null;
  /** The modulo-buildkit volume, already taken out of volumesBytes by the agent. */
  buildCacheBytes: number | null;
  volumesBytes: number | null;
  /** Sum of databases.volume_bytes, null when no database has been measured. */
  databaseVolumeBytes: number | null;
};

const KEYS: DiskSegmentKey[] = ["images", "buildCache", "databaseVolumes", "otherVolumes", "other"];

/**
 * Splits the disk into images, build cache, database volumes, other volumes and
 * everything else, so the parts never double count: database volumes are a part
 * of volumes (capped to it), the build cache is not in volumes, and "other"
 * (the rest of the used space) never goes below 0. When Docker's numbers add up
 * to more than the used space (the containerd store can report shared layers
 * twice) they are scaled down to fit and `scaled` is true, so segments plus free
 * always equal the total.
 */
export function diskSplit(i: DiskInput): DiskSplit {
  const used =
    i.totalBytes != null && i.freeBytes != null ? Math.max(0, i.totalBytes - i.freeBytes) : null;
  const dockerKnown = i.imagesBytes != null && i.buildCacheBytes != null && i.volumesBytes != null;

  let images: number | null = i.imagesBytes;
  let build: number | null = i.buildCacheBytes;
  let dbVol: number | null =
    i.databaseVolumeBytes == null
      ? null
      : i.volumesBytes == null
        ? i.databaseVolumeBytes
        : Math.min(i.databaseVolumeBytes, i.volumesBytes);
  let otherVol: number | null = i.volumesBytes == null ? null : i.volumesBytes - (dbVol ?? 0);
  let other: number | null = null;
  let scaled = false;

  // Without database sizes, the volumes stay one lump: other volumes, no split.
  if (i.databaseVolumeBytes == null && i.volumesBytes != null) otherVol = i.volumesBytes;

  if (used != null && dockerKnown) {
    const parts = (images ?? 0) + (build ?? 0) + (dbVol ?? 0) + (otherVol ?? 0);
    if (parts > used) {
      const k = parts === 0 ? 0 : used / parts;
      images = Math.floor((images ?? 0) * k);
      build = Math.floor((build ?? 0) * k);
      dbVol = dbVol == null ? null : Math.floor(dbVol * k);
      otherVol = Math.floor((otherVol ?? 0) * k);
      scaled = true;
    }
    const sum = (images ?? 0) + (build ?? 0) + (dbVol ?? 0) + (otherVol ?? 0);
    other = Math.max(0, used - sum);
  }

  const by: Record<DiskSegmentKey, number | null> = {
    images,
    buildCache: build,
    databaseVolumes: dbVol,
    otherVolumes: otherVol,
    other,
  };
  return {
    totalBytes: i.totalBytes,
    freeBytes: i.freeBytes,
    usedBytes: used,
    usedPct:
      used != null && i.totalBytes != null && i.totalBytes > 0
        ? Math.round((used / i.totalBytes) * 1000) / 10
        : null,
    segments: KEYS.map((key) => ({ key, bytes: by[key] })),
    scaled,
  };
}

export type DiskLevel = "ok" | "warn" | "critical";

export function diskLevel(pct: number | null): DiskLevel {
  if (pct == null) return "ok";
  if (pct >= DISK_CRITICAL_PCT) return "critical";
  if (pct >= DISK_WARN_PCT) return "warn";
  return "ok";
}

export type PlatformJob = {
  id: number;
  type: string;
  status: "queued" | "running";
  createdAt: string;
  project: string | null;
};

export type PlatformOverview = {
  now: string;
  stats: {
    sampledAt: string;
    stale: boolean;
    sourceErrors: string[];
    hostMemTotalBytes: number | null;
    hostMemAvailBytes: number | null;
    cpuBusyPct: number | null;
    load1: number | null;
    disk: DiskSplit;
  } | null;
  agent: {
    agentId: string;
    version: string | null;
    startedAt: string;
    lastSeenAt: string;
    runningBuilds: number;
    healthy: boolean;
    silentSeconds: number;
  } | null;
  queue: {
    queued: number;
    running: number;
    oldestQueuedSeconds: number | null;
    byType: { type: string; queued: number; running: number; oldestQueuedSeconds: number | null }[];
    jobs: PlatformJob[];
  };
  databases: {
    count: number;
    measured: number;
    volumeBytes: number | null;
    budgetBytes: number;
  };
};
