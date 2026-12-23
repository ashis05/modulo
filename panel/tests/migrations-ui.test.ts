import { readFileSync } from "node:fs";
import { join } from "node:path";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { foldLines, type LogLine } from "../src/web/components/Build";
import {
  nameMatches,
  RestoreBody,
  restoreReady,
  UndoBody,
} from "../src/web/components/ReleaseDialogs";
import { isReleaseKind, requestTitle } from "../src/web/lib/changes";
import { ApiFailure, errorMessage } from "../src/web/lib/errors";
import { databasesOf, formatBytes, runErrorText } from "../src/web/lib/releases";
import { AppliedList } from "../src/web/routes/AppMigrations";
import { RELEASE_FOLD } from "../src/web/routes/DeploymentDetail";

// The Migrations tab, the rollback dialogs, the project page and the folded release
// output in the deploy log.

const web = join(__dirname, "../src/web");
const read = (f: string) => readFileSync(join(web, f), "utf8");
const html = (el: Parameters<typeof renderToStaticMarkup>[0]) => renderToStaticMarkup(el);
const noop = () => {};

const line = (seq: number, text: string): LogLine => ({
  seq,
  ts: "2026-12-21T10:00:00Z",
  line: text,
});

describe("folding the release command out of the deploy log", () => {
  const lines = [
    line(0, "==> Cloning"),
    line(1, "==> Running the release command (timeout 300s)"),
    line(2, "migrating"),
    line(3, "done"),
    line(4, "==> The release command finished (exit 0, 2s)"),
    line(5, "==> Starting the new version"),
  ];
  it("groups the lines between the two markers and keeps everything in order", () => {
    const segs = foldLines(lines, RELEASE_FOLD);
    expect(segs.map((s) => s.type)).toEqual(["line", "group", "line"]);
    const g = segs[1];
    expect(g?.type === "group" && g.body.map((l) => l.line)).toEqual(["migrating", "done"]);
    expect(g?.type === "group" && g.tail?.seq).toBe(4);
    const flat = segs.flatMap((s) =>
      s.type === "line"
        ? [s.line.seq]
        : [s.head.seq, ...s.body.map((b) => b.seq), s.tail?.seq ?? -1],
    );
    expect(flat).toEqual([0, 1, 2, 3, 4, 5]);
  });
  it("a release that is still running is an open group with no tail", () => {
    const segs = foldLines(lines.slice(0, 4), RELEASE_FOLD);
    const g = segs[1];
    expect(g?.type).toBe("group");
    expect(g?.type === "group" && g.tail).toBeNull();
  });
  it("every way the release ends closes the group", () => {
    for (const end of [
      "==> The release command failed (exit 1, 3s)",
      "==> The release command was interrupted",
      "==> The release command did not finish within 300s and was stopped",
      "==> The release command could not be started; the image may have no /bin/sh",
    ]) {
      expect(RELEASE_FOLD.end.test(end)).toBe(true);
    }
  });
  it("with no fold, or no marker, every line stays plain", () => {
    expect(foldLines(lines, undefined).every((s) => s.type === "line")).toBe(true);
    expect(foldLines(lines.slice(0, 1), RELEASE_FOLD).every((s) => s.type === "line")).toBe(true);
  });
  it("the markers are the text the agent writes", () => {
    const go = readFileSync(join(__dirname, "../../agent/internal/deploy/release.go"), "utf8");
    expect(go).toContain("==> Running the release command");
    for (const m of [
      "finished",
      "failed",
      "was interrupted",
      "did not finish",
      "could not be started",
    ])
      expect(go).toContain(`==> The release command ${m}`);
  });
  it("the log pane renders the group as a details element", () => {
    const src = read("components/Build.tsx");
    expect(src).toContain('<details key={seg.head.seq} className="ap-fold" open>');
    expect(read("routes/DeploymentDetail.tsx")).toContain("fold={RELEASE_FOLD}");
  });
});

describe("the dialogs", () => {
  it("the typed name must match exactly", () => {
    expect(nameMatches("web", "web")).toBe(true);
    expect(nameMatches("web ", "web")).toBe(false);
    expect(nameMatches("WEB", "web")).toBe(false);
    expect(nameMatches("", "web")).toBe(false);
  });
  it("restore needs the name and the box", () => {
    expect(restoreReady("web", "web", false)).toBe(false);
    expect(restoreReady("we", "web", true)).toBe(false);
    expect(restoreReady("web", "web", true)).toBe(true);
  });
  it("undo states the command, that the app keeps running and that code may expect the migration", () => {
    const out = html(
      createElement(UndoBody, {
        app: "web",
        command: "npx prisma migrate resolve",
        approver: true,
        typed: "",
        onTyped: noop,
      }),
    );
    expect(out).toContain("npx prisma migrate resolve");
    expect(out).toContain("The app keeps running");
    expect(out).toContain("may expect the migration");
    expect(out).toContain("Type web to confirm");
    expect(out).not.toContain("has to approve");
  });
  it("a member is told an admin has to approve", () => {
    const out = html(
      createElement(UndoBody, {
        app: "web",
        command: "x",
        approver: false,
        typed: "",
        onTyped: noop,
      }),
    );
    expect(out).toContain("A project admin has to approve");
  });
  it("restore lists every app that will stop, warns about lost data and the safety copy", () => {
    const out = html(
      createElement(RestoreBody, {
        app: "web",
        target: {
          id: "s1",
          database: "pg-main",
          createdAt: "2026-12-20T10:00:00Z",
          bytes: 2048,
          linkedApps: ["api", "web", "worker"],
        },
        approver: false,
        typed: "",
        onTyped: noop,
        understood: false,
        onUnderstood: noop,
      }),
    );
    for (const a of ["api", "web", "worker", "pg-main"]) expect(out).toContain(a);
    expect(out).toContain("These apps will be stopped");
    expect(out).toContain("Everything written since then is lost");
    expect(out).toContain("A copy of the current data is saved first");
    expect(out).toContain("I understand data written since");
    expect(out).toContain("A project admin has to approve");
    expect(out).toContain("2.0 KB");
  });
  it("restore names the requesting app even if the link list lacks it", () => {
    const out = html(
      createElement(RestoreBody, {
        app: "web",
        target: {
          id: "s1",
          database: "d",
          createdAt: "2026-12-20T10:00:00Z",
          bytes: null,
          linkedApps: [],
        },
        approver: true,
        typed: "",
        onTyped: noop,
        understood: false,
        onUnderstood: noop,
      }),
    );
    expect(out).toContain("web");
    expect(out).toContain("unknown size");
  });
  it("buttons say request for a member and the confirm is gated on the typed name", () => {
    const src = read("components/ReleaseDialogs.tsx");
    expect(src).toContain('approver ? "Undo last migration" : "Request undo"');
    expect(src).toContain('approver ? "Restore database" : "Request restore"');
    expect(src).toContain("!nameMatches(typed, app)");
    expect(src).toContain("!restoreReady(typed, app, understood)");
  });
});

describe("the Migrations tab", () => {
  const src = read("routes/AppMigrations.tsx");
  it("gates the actions by role and shows request wording to a member", () => {
    expect(src).toContain('access.can("deploy.trigger")');
    expect(src).toContain('access.can("deploy.approve")');
    expect(src).toContain('access.can("database.read")');
    expect(src).toMatch(/<Gated allowed=\{canAct\} needs=\{access\.needs\("deploy\.trigger"\)\}>/);
    expect(src).toContain("RequestedNotice");
  });
  it("blocks the buttons while an action runs or a deploy is going", () => {
    expect(src).toContain("s?.action");
    expect(src).toContain("s?.deployInProgress");
  });
  it("has the four sections", () => {
    for (const h of ["Release runs", "Applied migrations", "Snapshots", "Undo last migration"])
      expect(src).toContain(h);
  });
  it("handles an unrecognized database and a populated one", () => {
    const none = html(
      createElement(AppliedList, {
        answer: {
          database: "pg",
          applied: {
            recognized: false,
            tools: [],
            unreadable: [],
            migrations: [],
            truncated: false,
          },
        },
      }),
    );
    expect(none).toContain("No migration table recognized");
    const some = html(
      createElement(AppliedList, {
        answer: {
          database: "pg",
          applied: {
            recognized: true,
            tools: ["prisma"],
            unreadable: [],
            truncated: false,
            migrations: [
              { tool: "prisma", name: "20261201_init", applied_at: "2026-12-01T10:00:00Z" },
            ],
          },
        },
      }),
    );
    expect(some).toContain("Prisma");
    expect(some).toContain("20261201_init");
  });
  it("a 409 database_required lists the databases for the picker", () => {
    const e = new ApiFailure(409, "database_required", { databases: ["a", "b"] });
    expect(databasesOf(e)).toEqual(["a", "b"]);
    expect(databasesOf(new ApiFailure(409, "no_database"))).toEqual([]);
    expect(databasesOf(new Error("x"))).toEqual([]);
  });
  it("polls a 202 until the answer is in", () => {
    const lib = read("lib/releases.ts");
    expect(lib).toContain("applied.requests");
  });
  it("has no inline styles and no raw HTML", () => {
    for (const f of [
      "routes/AppMigrations.tsx",
      "routes/ProjectMigrations.tsx",
      "components/ReleaseDialogs.tsx",
    ]) {
      expect(read(f)).not.toMatch(/style=\{\{/);
      expect(read(f)).not.toContain("dangerouslySetInnerHTML");
    }
  });
});

describe("the project page and routes", () => {
  it("is open to every member and linked from both sidebars and the router", () => {
    const nav = read("lib/nav.ts");
    expect(nav.match(/id: "migrations"/g)).toHaveLength(2);
    expect(nav).not.toMatch(/id: "migrations"[^}]*action:/);
    const router = read("router.tsx");
    expect(router).toContain('path: "/migrations"');
    expect(router.match(/path: "\/migrations"/g)).toHaveLength(2);
    expect(router).toContain("appMigrationsRoute,");
    expect(router).toContain("projectMigrationsRoute,");
  });
  it("links every app to its tab", () => {
    const src = read("routes/ProjectMigrations.tsx");
    expect(src).toContain("/projects/$slug/apps/$app/migrations");
    expect(src).toContain("a.action");
  });
});

describe("words", () => {
  it("every release error code has plain words, and none shows the raw code", () => {
    const contracts = readFileSync(join(web, "../shared/contracts.ts"), "utf8");
    const codes = [...contracts.matchAll(/export const ReleaseErr\w+ = "([a-z_]+)"/g)].map(
      (m) => m[1],
    );
    expect(codes.length).toBeGreaterThan(10);
    for (const c of codes) {
      expect(runErrorText(c)).toBeTruthy();
      expect(runErrorText(c)).not.toContain("_");
    }
    expect(runErrorText("something_new")).toBe("It failed.");
    expect(runErrorText(null)).toBeNull();
  });
  it("sizes are readable and a missing one is not made up", () => {
    expect(formatBytes(0)).toBe("0 B");
    expect(formatBytes(1536)).toBe("1.5 KB");
    expect(formatBytes(5 * 1024 * 1024)).toBe("5.0 MB");
    expect(formatBytes(null)).toBe("unknown size");
  });
  it("the new 409 codes read kindly", () => {
    for (const c of [
      "wrong_name",
      "no_rollback_command",
      "deploy_in_progress",
      "action_in_progress",
      "snapshot_gone",
    ])
      expect(errorMessage(new ApiFailure(409, c))).not.toMatch(/Something went wrong/);
  });
  it("approval requests of the new kinds have titles and are recognised", () => {
    expect(requestTitle({ kind: "release_rollback", appSlug: "web" })).toBe(
      "Undo the last migration of web",
    );
    expect(requestTitle({ kind: "release_restore", appSlug: "web" })).toBe(
      "Restore the database of web",
    );
    expect(isReleaseKind("release_restore")).toBe(true);
    expect(isReleaseKind("redeploy")).toBe(false);
  });
});
