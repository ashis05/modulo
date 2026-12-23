import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import {
  type DiskInput,
  diskLevel,
  diskSplit,
  type PlatformOverview,
} from "../src/shared/platform";
import { PlatformView, PRUNE_TEXT, span } from "../src/web/routes/PlatformOverview";

const GB = 1024 ** 3;

const input = (o: Partial<DiskInput> = {}): DiskInput => ({
  totalBytes: 110 * GB,
  freeBytes: 62 * GB,
  imagesBytes: 17 * GB,
  buildCacheBytes: 7 * GB,
  volumesBytes: 3 * GB,
  databaseVolumeBytes: 2 * GB,
  ...o,
});

const sum = (d: ReturnType<typeof diskSplit>) => d.segments.reduce((a, s) => a + (s.bytes ?? 0), 0);
const seg = (d: ReturnType<typeof diskSplit>, k: string) =>
  d.segments.find((s) => s.key === k)?.bytes;

describe("diskSplit", () => {
  it("adds up: segments plus free equal the total", () => {
    const d = diskSplit(input());
    expect(d.usedBytes).toBe(48 * GB);
    expect(seg(d, "images")).toBe(17 * GB);
    expect(seg(d, "buildCache")).toBe(7 * GB);
    expect(seg(d, "databaseVolumes")).toBe(2 * GB);
    expect(seg(d, "otherVolumes")).toBe(1 * GB);
    expect(seg(d, "other")).toBe(21 * GB);
    expect(sum(d) + (d.freeBytes ?? 0)).toBe(d.totalBytes);
    expect(d.scaled).toBe(false);
    expect(d.usedPct).toBe(43.6);
  });

  it("does not count database volumes twice: they are part of volumes", () => {
    const d = diskSplit(input({ volumesBytes: 3 * GB, databaseVolumeBytes: 3 * GB }));
    expect(seg(d, "databaseVolumes")).toBe(3 * GB);
    expect(seg(d, "otherVolumes")).toBe(0);
    expect((seg(d, "databaseVolumes") ?? 0) + (seg(d, "otherVolumes") ?? 0)).toBe(3 * GB);
  });

  it("caps database volumes at Docker's volumes total", () => {
    const d = diskSplit(input({ volumesBytes: 1 * GB, databaseVolumeBytes: 9 * GB }));
    expect(seg(d, "databaseVolumes")).toBe(1 * GB);
    expect(seg(d, "otherVolumes")).toBe(0);
  });

  it("never lets other go negative and scales overlapping Docker numbers to fit", () => {
    const d = diskSplit(input({ imagesBytes: 90 * GB })); // 90 + 7 + 3 = 100 > 48 used
    expect(d.scaled).toBe(true);
    expect(seg(d, "other")).toBeGreaterThanOrEqual(0);
    expect(sum(d) + (d.freeBytes ?? 0)).toBe(d.totalBytes);
    for (const s of d.segments) expect(s.bytes).toBeGreaterThanOrEqual(0);
  });

  it("keeps unknowns null, never 0, when Docker is down", () => {
    const d = diskSplit(
      input({
        imagesBytes: null,
        buildCacheBytes: null,
        volumesBytes: null,
        databaseVolumeBytes: null,
      }),
    );
    expect(d.usedBytes).toBe(48 * GB);
    expect(d.segments.every((s) => s.bytes === null)).toBe(true);
  });

  it("keeps the disk null when Prometheus is down", () => {
    const d = diskSplit(input({ totalBytes: null, freeBytes: null }));
    expect(d.usedBytes).toBeNull();
    expect(d.usedPct).toBeNull();
    expect(seg(d, "other")).toBeNull();
    expect(seg(d, "images")).toBe(17 * GB); // Docker's own numbers still show
  });

  it("shows volumes as one lump when no database is measured", () => {
    const d = diskSplit(input({ databaseVolumeBytes: null }));
    expect(seg(d, "databaseVolumes")).toBeNull();
    expect(seg(d, "otherVolumes")).toBe(3 * GB);
  });
});

describe("diskLevel", () => {
  it("warns at 85 and goes critical at 95", () => {
    expect(diskLevel(84.9)).toBe("ok");
    expect(diskLevel(85)).toBe("warn");
    expect(diskLevel(94.9)).toBe("warn");
    expect(diskLevel(95)).toBe("critical");
    expect(diskLevel(null)).toBe("ok");
  });
});

function data(o: Partial<PlatformOverview> = {}): PlatformOverview {
  return {
    now: new Date().toISOString(),
    stats: {
      sampledAt: new Date(Date.now() - 3 * 60_000).toISOString(),
      stale: false,
      sourceErrors: [],
      hostMemTotalBytes: 16 * GB,
      hostMemAvailBytes: 12 * GB,
      cpuBusyPct: 22,
      load1: 0.75,
      disk: diskSplit(input()),
    },
    agent: {
      agentId: "a",
      version: "0.1.0",
      startedAt: new Date(Date.now() - 86400_000).toISOString(),
      lastSeenAt: new Date().toISOString(),
      runningBuilds: 0,
      healthy: true,
      silentSeconds: 2,
    },
    queue: { queued: 0, running: 0, oldestQueuedSeconds: null, byType: [], jobs: [] },
    databases: { count: 1, measured: 1, volumeBytes: 2 * GB, budgetBytes: 10 * GB },
    ...o,
  };
}

const html = (d: PlatformOverview) =>
  renderToStaticMarkup(createElement(PlatformView, { data: d, onPrune: () => {} }));

describe("PlatformView", () => {
  it("shows a healthy agent and no banners for a normal day", () => {
    const h = html(data());
    expect(h).toContain("Healthy");
    expect(h).not.toContain("banner");
    expect(h).toContain("Nothing is queued or running.");
  });

  it("shows the agent-down banner", () => {
    const d = data();
    d.agent = { ...(d.agent as NonNullable<typeof d.agent>), healthy: false, silentSeconds: 240 };
    const h = html(d);
    expect(h).toContain("The agent has been silent for 4 min.");
    expect(h).toContain("Not responding");
  });

  it("shows the stale banner", () => {
    const d = data();
    (d.stats as NonNullable<typeof d.stats>).stale = true;
    expect(html(d)).toContain("These numbers are old.");
  });

  it("shows the 85 and 95 percent banners with Prune now", () => {
    const warn = data();
    warn.stats = {
      ...(warn.stats as NonNullable<typeof warn.stats>),
      disk: diskSplit(input({ freeBytes: 11 * GB })),
    };
    expect(html(warn)).toContain("Disk is 90% full.");
    expect(html(warn)).toContain("Prune now");
    const crit = data();
    crit.stats = {
      ...(crit.stats as NonNullable<typeof crit.stats>),
      disk: diskSplit(input({ freeBytes: 3 * GB })),
    };
    const h = html(crit);
    expect(h).toContain("Disk is 97.3% full.");
    expect(h).toContain("banner bad");
  });

  it("shows a dash, not zero, for a missing source", () => {
    const d = data();
    d.stats = {
      ...(d.stats as NonNullable<typeof d.stats>),
      hostMemTotalBytes: null,
      hostMemAvailBytes: null,
      cpuBusyPct: null,
      load1: null,
      sourceErrors: ["prometheus_not_configured"],
      disk: diskSplit(input({ totalBytes: null, freeBytes: null })),
    };
    const h = html(d);
    expect(h).toContain("Prometheus isn&#x27;t set up");
    expect(h).toMatch(/<span class="mono muted">-<\/span>/);
    expect(h).not.toContain("0 B");
    expect(h).not.toContain(">0%<");
    // Docker's numbers still show.
    expect(h).toContain("17.00 GB");
  });

  it("asks for a first sample when there is none, and for an agent when none ever reported", () => {
    const h = html(data({ stats: null, agent: null }));
    expect(h).toContain("No sample yet.");
    expect(h).toContain("No agent has reported yet.");
  });

  it("lists queued and running jobs", () => {
    const h = html(
      data({
        queue: {
          queued: 1,
          running: 1,
          oldestQueuedSeconds: 12,
          byType: [],
          jobs: [
            {
              id: 1,
              type: "build",
              status: "running",
              createdAt: new Date(Date.now() - 40_000).toISOString(),
              project: "demo",
            },
            {
              id: 2,
              type: "build",
              status: "queued",
              createdAt: new Date(Date.now() - 12_000).toISOString(),
              project: "carol-side",
            },
          ],
        },
      }),
    );
    expect(h).toContain("1 waiting, 1 running, oldest waiting 12 s");
    expect(h).toContain("demo");
    expect(h).toContain("Waiting");
  });
});

describe("copy", () => {
  it("formats spans", () => {
    expect(span(5)).toBe("5 s");
    expect(span(180)).toBe("3 min");
    expect(span(7200)).toBe("2 h");
  });

  it("the prune confirm names what is deleted and what is not, with no em dashes", () => {
    expect(PRUNE_TEXT).toContain("build cache");
    expect(PRUNE_TEXT).toContain("30 days");
    expect(PRUNE_TEXT).toContain("does not remove images");
    expect(PRUNE_TEXT).not.toContain("—");
  });
});
