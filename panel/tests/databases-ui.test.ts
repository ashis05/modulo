import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { type DbPerms, quotaPct } from "../src/web/components/DatabaseCard";
import {
  envKeyProblem,
  freeKey,
  nameProblem,
  takenKeys,
} from "../src/web/components/DatabaseDialogs";
import type { DatabaseRow, DatabasesData } from "../src/web/lib/queries";
import { DatabasesView } from "../src/web/routes/Databases";

const noop = () => {};
const platform = {
  used: 1,
  limit: 12,
  diskQuotaMbUsed: 0,
  diskQuotaMbLimit: 1,
  memoryMbUsed: 0,
  memoryMbLimit: 1,
};
const link = (envKey: string, needsRedeploy: boolean) => ({
  app: "reader",
  appName: "reader",
  envKey,
  updatedAt: "2026-12-07T00:00:00.000Z",
  needsRedeploy,
});
const MB = 1024 * 1024;
const row = (over: Partial<DatabaseRow>): DatabaseRow => ({
  id: "d1",
  slug: "main",
  name: "main",
  healthAt: null,
  cpuMillis: 1000,
  diskQuotaMb: 1024,
  volumeAt: null,
  createdAt: "2026-12-07T00:00:00.000Z",
  kind: "postgres",
  version: "18",
  status: "ready",
  health: "healthy",
  error: null,
  deleteBlockedCode: null,
  finalBackup: false,
  rotationPending: false,
  memoryMb: 512,
  quotaMb: 1024,
  volumeBytes: 300 * MB,
  overQuota: false,
  readOnlyGuard: false,
  createdVia: "panel",
  sourceApp: null,
  links: [],
  ...over,
});
const none: DbPerms = {
  read: false,
  add: false,
  link: false,
  restart: false,
  rotate: false,
  del: false,
  skipFinal: false,
  redeploy: false,
  needs: () => "owner",
};
// `read` stays false in these tests: the Open button is a router Link.
const admin: DbPerms = {
  ...none,
  add: true,
  link: true,
  restart: true,
  rotate: true,
  redeploy: true,
};

function html(dbs: DatabaseRow[] | undefined, perms: DbPerms, o: { error?: unknown } = {}) {
  const data: DatabasesData | undefined = dbs && {
    databases: dbs,
    budget: { used: dbs.length, limit: 4, platform: platform },
  };
  return renderToStaticMarkup(
    createElement(
      Tooltip.Provider,
      null,
      createElement(DatabasesView, {
        slug: "demo",
        data,
        loading: !dbs && !o.error,
        error: o.error ?? null,
        perms,
        onAdd: noop,
        dbProps: () => ({
          onLink: noop,
          onRestart: noop,
          onRotate: noop,
          onDelete: noop,
          onRetry: noop,
          onRedeploy: noop,
        }),
      }),
    ),
  );
}

const stale = [link("DATABASE_URL", true)];

describe("Databases screen states", () => {
  it("always shows the no-backup banner", () => {
    expect(html([], admin)).toContain("Backups are per project.");
    expect(html(undefined, admin)).toContain("Backups are per project.");
  });

  it("empty state offers Add only to who can add", () => {
    expect(html([], admin)).toContain("Add database");
    expect(html([], none)).not.toContain("Add database");
  });

  it("a viewer sees the card without any action button", () => {
    const out = html([row({ links: stale })], none);
    expect(out).toContain("main");
    expect(out).toContain("needs redeploy");
    expect(out).not.toContain("Restart");
    expect(out).not.toContain("Delete");
    expect(out).not.toContain("Redeploy linked apps");
    expect(out).not.toContain("Rotate password");
  });

  it("never prints a password or URL value", () => {
    const out = html([row({})], admin);
    expect(out).toContain("Write-only, included in DATABASE_URL");
    expect(out).not.toMatch(/postgres:\/\//);
  });

  it("a redis card names REDIS_URL and the port", () => {
    const out = html([row({ kind: "redis", version: "8", name: "cache" })], admin);
    expect(out).toContain("cache:6379");
    expect(out).toContain("REDIS_URL");
  });

  it("an admin sees link, restart, rotate and delete", () => {
    const out = html([row({})], admin);
    expect(out).toContain("Link apps");
    expect(out).toContain("Restart");
    expect(out).toContain("Rotate password");
    expect(out).toContain("Delete");
  });

  it("a delete stopped by its final backup says why and how to go on", () => {
    const out = html([row({ deleteBlockedCode: "endpoint_unreachable" })], admin);
    expect(out).toContain("Delete stopped: the final backup failed");
    expect(out).toContain("could not be reached");
    expect(out).toContain("no backup");
    expect(html([row({ status: "deleting", deleteBlockedCode: "x_y" })], admin)).not.toContain(
      "Delete stopped",
    );
  });

  it("rotate is disabled unless the database is ready", () => {
    const out = html([row({ status: "error", error: "x" })], admin);
    expect(out).toMatch(/<button[^>]*disabled[^>]*>(?:(?!<\/button>).)*Rotate password/s);
  });

  it("error card shows the reason and Retry", () => {
    const out = html(
      [row({ status: "error", error: "Postgres exited right after starting." })],
      admin,
    );
    expect(out).toContain("start.");
    expect(out).toContain("Postgres exited right after starting.");
    expect(out).toContain("Retry");
  });

  it("a missing volume says so and offers no Retry", () => {
    const out = html([row({ status: "error", health: "missing" })], admin);
    expect(out).toContain("The data volume is missing.");
    expect(out).toContain("Ask an admin.");
    expect(out).not.toContain("Retry");
  });

  it("the guard banner and read-only tag show at 120%", () => {
    const out = html([row({ readOnlyGuard: true, volumeBytes: 1229 * MB })], admin);
    expect(out).toContain("Writes are blocked.");
    expect(out).toContain("read-only");
    expect(out).toContain("120%");
  });

  it("a near-quota warning at 86%", () => {
    expect(html([row({ volumeBytes: 880 * MB })], admin)).toContain("Near quota.");
  });

  it("shows the modulo.yml tag and the redeploy banner", () => {
    const out = html([row({ createdVia: "modulo_yml", sourceApp: "reader", links: stale })], admin);
    expect(out).toContain("created by modulo.yml from reader");
    expect(out).toContain("1 linked app needs a redeploy");
    expect(out).toContain("Redeploy linked apps");
  });

  it("a creating card has no actions", () => {
    const out = html([row({ status: "creating", volumeBytes: null })], admin);
    expect(out).toContain("Creating the volume");
    expect(out).not.toContain("Restart");
  });

  it("an error response shows a banner, not data", () => {
    expect(html(undefined, admin, { error: new Error("x") })).toContain("load this.");
  });
});

describe("dialog rules", () => {
  it("quota percent is null until measured", () => {
    expect(quotaPct({ volumeBytes: null, quotaMb: 1024 })).toBeNull();
    expect(quotaPct({ volumeBytes: 512 * MB, quotaMb: 1024 })).toBe(50);
  });
  it("names follow the database rule", () => {
    expect(nameProblem("analytics")).toBeNull();
    expect(nameProblem("1abc")).not.toBeNull();
    expect(nameProblem("a--b")).not.toBeNull();
    expect(nameProblem("a".repeat(31))).not.toBeNull();
  });
  it("variable names refuse reserved ones", () => {
    expect(envKeyProblem("DATABASE_URL_2")).toBeNull();
    expect(envKeyProblem("PORT")).not.toBeNull();
    expect(envKeyProblem("9X")).not.toBeNull();
  });
  it("suggests another variable name when the default is taken", () => {
    const dbs = [row({ links: [link("DATABASE_URL", false)] })];
    expect(freeKey("postgres", takenKeys(dbs, "reader"))).toBe("DATABASE_URL_2");
    expect(freeKey("postgres", takenKeys(dbs, "lab"))).toBe("DATABASE_URL");
    expect(freeKey("redis", takenKeys(dbs, "reader"))).toBe("REDIS_URL");
    // Editing the links of the database itself ignores its own rows.
    expect(freeKey("postgres", takenKeys(dbs, "reader", "main"))).toBe("DATABASE_URL");
  });
});
