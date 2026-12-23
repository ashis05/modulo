import {
  ACTIONS,
  type Action,
  actionsFor,
  allowed,
  crashLinesAction,
  MIN_ROLE,
  obsAction,
  ROLES,
} from "@server/permissions";
import { describe, expect, it } from "vitest";

const rank = (r: (typeof ROLES)[number]) => ROLES.indexOf(r);

describe("allowed", () => {
  it("matches the table for every role and action", () => {
    for (const role of ROLES)
      for (const action of ACTIONS)
        expect(allowed(role, false, action)).toBe(rank(role) >= rank(MIN_ROLE[action]));
  });

  it.each<[string, Action, boolean, boolean, boolean, boolean]>([
    ["see", "project.view", true, true, true, true],
    ["redeploy", "deploy.trigger", false, true, true, true],
    ["env", "env.edit", false, true, true, true],
    ["apps", "app.manage", false, false, true, true],
    ["members", "member.manage", false, false, true, true],
    ["delete", "project.delete", false, false, false, true],
  ])("%s", (_n, action, viewer, developer, admin, owner) => {
    expect([viewer, developer, admin, owner]).toEqual(ROLES.map((r) => allowed(r, false, action)));
  });

  it("observability: logs and metrics at viewer, a database's logs at developer", () => {
    expect(MIN_ROLE["logs.view"]).toBe("viewer");
    expect(MIN_ROLE["metrics.view"]).toBe("viewer");
    expect(MIN_ROLE["database.logs"]).toBe("developer");
  });

  it("crates: browsing is developer, rotating a key is admin, deleting is owner", () => {
    expect(MIN_ROLE["crate.view"]).toBe("viewer");
    expect(MIN_ROLE["crate.browse"]).toBe("developer");
    expect(MIN_ROLE["crate.upload"]).toBe("developer");
    expect(MIN_ROLE["crate.delete_object"]).toBe("developer");
    expect(MIN_ROLE["crate.add"]).toBe("developer");
    expect(MIN_ROLE["crate.link"]).toBe("developer");
    expect(MIN_ROLE["crate.rotate"]).toBe("admin");
    expect(MIN_ROLE["crate.quota"]).toBe("admin");
    expect(MIN_ROLE["crate.delete"]).toBe("owner");
    // A viewer sees a crate but cannot download from it.
    expect(allowed("viewer", false, "crate.view")).toBe(true);
    expect(allowed("viewer", false, "crate.browse")).toBe(false);
  });

  it("picks the action from the target, not only the kind", () => {
    expect(obsAction("logs", "app")).toBe("logs.view");
    expect(obsAction("tail", "app")).toBe("logs.view");
    expect(obsAction("metrics", "app")).toBe("metrics.view");
    expect(obsAction("logs", "database")).toBe("database.logs");
    expect(obsAction("tail", "database")).toBe("database.logs");
    expect(obsAction("metrics", "database")).toBe("metrics.view");
    expect(crashLinesAction("app")).toBe("logs.view");
    expect(crashLinesAction("database")).toBe("database.logs");
    // A viewer sees a database's metrics but neither its logs nor its crash lines.
    expect(allowed("viewer", false, obsAction("metrics", "database"))).toBe(true);
    expect(allowed("viewer", false, obsAction("logs", "database"))).toBe(false);
    expect(allowed("viewer", false, crashLinesAction("database"))).toBe(false);
    expect(allowed("developer", false, obsAction("tail", "database"))).toBe(true);
  });

  it("gives non-members nothing", () => {
    for (const a of ACTIONS) expect(allowed(null, false, a)).toBe(false);
  });

  it("lets platform admins do everything, member or not", () => {
    for (const a of ACTIONS) {
      expect(allowed(null, true, a)).toBe(true);
      expect(allowed("viewer", true, a)).toBe(true);
    }
  });

  it("lists a role's actions", () => {
    expect(actionsFor("viewer", false)).toEqual([
      "project.view",
      "logs.view",
      "metrics.view",
      "crate.view",
    ]);
    expect(actionsFor("owner", false)).toEqual(ACTIONS);
    expect(actionsFor(null, false)).toEqual([]);
  });
});
