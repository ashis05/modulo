import { randomUUID } from "node:crypto";
import { db, jobs, releaseRuns } from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import { eq } from "drizzle-orm";
import { beforeEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

// A direct API call to every release route, by every role below the one it needs.
// The role check runs before any app or run is looked up, so the refusals do not depend
// on the rows existing; the sweep also proves no job or release run is written.

beforeEach(() => resetRateLimits());

describe("release routes refuse callers below the needed role", () => {
  it("answers anonymous 401, outsiders 404, and viewers or developers 403 where the route needs more", async () => {
    const admin = await makeUser();
    const dev = await makeUser();
    const viewer = await makeUser();
    const outsider = await makeUser();
    const project = await makeProject([
      [admin, "admin"],
      [dev, "developer"],
      [viewer, "viewer"],
    ]);
    const p = `/api/projects/${project.slug}`;
    const app = `${p}/apps/ghost`;
    const id = randomUUID();
    const body = { confirmName: "ghost", snapshotId: id };

    type Route = { method: string; path: string; body?: unknown; below: Array<typeof viewer> };
    // "below" is who gets a 403 (a role under the one the route needs).
    const routes: Route[] = [
      { method: "GET", path: `${app}/releases`, below: [] },
      { method: "GET", path: `${app}/release-state`, below: [] },
      { method: "GET", path: `${app}/snapshots`, below: [] },
      { method: "GET", path: `${app}/releases/${id}`, below: [] },
      { method: "GET", path: `${app}/releases/${id}/log`, below: [] },
      { method: "GET", path: `${p}/migrations`, below: [] },
      { method: "GET", path: `${app}/migrations/applied`, below: [viewer] },
      { method: "GET", path: `${app}/migrations/applied/requests/${id}`, below: [viewer] },
      { method: "POST", path: `${app}/releases/rollback`, body, below: [viewer] },
      { method: "POST", path: `${app}/releases/restore`, body, below: [viewer] },
      {
        method: "POST",
        path: `${p}/changes/${id}/approve`,
        body: { planHash: "0".repeat(64), confirmName: "ghost" },
        below: [viewer, dev],
      },
      { method: "PATCH", path: app, body: { releaseCommand: "rm -rf /" }, below: [viewer, dev] },
    ];

    for (const r of routes) {
      const label = `${r.method} ${r.path.replace(p, "")}`;
      expect([label, (await request(null, r.method, r.path, r.body)).status]).toEqual([label, 401]);
      expect([label, (await request(outsider, r.method, r.path, r.body)).status]).toEqual([
        label,
        404,
      ]);
      for (const u of r.below)
        expect([label, (await request(u, r.method, r.path, r.body)).status]).toEqual([label, 403]);
    }

    // Nothing was queued and no run was written by any of the refused calls.
    expect(await db().select().from(jobs).where(eq(jobs.projectId, project.id))).toHaveLength(0);
    expect(
      await db().select().from(releaseRuns).where(eq(releaseRuns.projectId, project.id)),
    ).toHaveLength(0);
  });
});
