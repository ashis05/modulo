import { readFileSync } from "node:fs";
import { join } from "node:path";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { type ChangeData, ChangeDetailView } from "../src/web/components/ChangeDetail";
import { PlanView, Who } from "../src/web/components/Changes";
import { SourceCard, type SourceRow } from "../src/web/components/ConnectRepo";
import {
  approveOutcome,
  canApprove,
  clip,
  describeItem,
  groupOf,
  hasProblems,
  kindSentence,
  managedKeys,
  type PlanItem,
  parseProblems,
  planSummary,
  removalsBody,
  removalsComplete,
  requestedId,
  requestLabel,
  requestTitle,
  whoLabel,
} from "../src/web/lib/changes";
import { ApiFailure, errorMessage } from "../src/web/lib/errors";

// The approvals screens. Plan items in plain words, the approve flow (stale plan,
// removals, problems), the buttons that depend on the role, and text from outside as text.

const web = join(__dirname, "../src/web");
const read = (f: string) => readFileSync(join(web, f), "utf8");
const html = (el: Parameters<typeof renderToStaticMarkup>[0]) =>
  renderToStaticMarkup(createElement(Tooltip.Provider, null, el));

const ALL_TYPES: PlanItem[] = [
  {
    type: "app_create",
    app: "shop-api",
    fields: [
      { field: "root", from: "", to: "services/api" },
      { field: "port", from: "", to: "8080" },
    ],
  },
  { type: "app_adopt", app: "web", fields: [{ field: "memory", from: "256", to: "512" }] },
  {
    type: "app_update",
    app: "web",
    fields: [{ field: "port", from: "3000", to: "8080" }],
  },
  { type: "field_release", app: "web", fields: [{ field: "cpu", from: "500", to: "" }] },
  { type: "app_remove", app: "old-app" },
  { type: "database_create", database: "main" },
  { type: "database_link", app: "web", database: "main" },
  { type: "link_release", app: "web", database: "main" },
  { type: "app_deploy", app: "web" },
  { type: "problem", message: "The name api is taken." },
  { type: "note", message: "Database main is version 17 in the file and 16 here." },
];

const none = () => {};

describe("plan items in plain words", () => {
  it("describes every plan item type", () => {
    const titles = ALL_TYPES.map((i) => describeItem(i).title);
    expect(titles).toEqual([
      "Create the app shop-api",
      "Let the file manage the existing app web",
      "Change the app web",
      "Stop managing settings of web",
      "old-app is no longer in the file",
      "Create the database main",
      "Link the database main to web",
      "Stop managing the link from web to main",
      "Build and deploy web",
      "Problem",
      "Note",
    ]);
  });

  it("groups items: problems, changes, deployments, notes", () => {
    expect(ALL_TYPES.map((i) => groupOf(i.type))).toEqual([
      "change",
      "change",
      "change",
      "change",
      "change",
      "change",
      "change",
      "change",
      "deploy",
      "problem",
      "note",
    ]);
  });

  it("an update shows the old and the new value; a create shows the new one only", () => {
    const up = describeItem(ALL_TYPES[2] as PlanItem);
    expect(up.fields).toEqual([{ label: "Port", from: "3000", to: "8080" }]);
    const created = describeItem(ALL_TYPES[0] as PlanItem);
    expect(created.fields.every((f) => f.from === null)).toBe(true);
    expect(created.fields.map((f) => f.label)).toEqual(["Root directory", "Port"]);
  });

  it("an empty old value reads as not set", () => {
    const v = describeItem({
      type: "app_update",
      app: "a",
      fields: [{ field: "health", from: "", to: "/healthz" }],
    });
    expect(v.fields[0]).toEqual({ label: "Health check path", from: "not set", to: "/healthz" });
  });

  it("an unknown type is shown as text, not hidden", () => {
    const v = describeItem({ type: "something_new", message: "hello" });
    expect(v.title).toBe("something_new");
    expect(v.detail).toBe("hello");
  });

  it("summarises a plan for a list row", () => {
    expect(planSummary(ALL_TYPES)).toBe("8 changes, 1 deploy, 1 problem");
    expect(planSummary([])).toBe("");
  });
});

describe("the plan on screen", () => {
  const out = html(
    createElement(PlanView, { plan: ALL_TYPES, choices: {}, onChoice: none, canChoose: true }),
  );

  it("shows problems, changes, deployments and notes as separate groups", () => {
    const order = ["Problems", "Changes", "Deployments", "Notes"].map((g) =>
      out.indexOf(`aria-label="${g}"`),
    );
    expect(order.every((i) => i >= 0)).toBe(true);
    expect([...order].sort((a, b) => a - b)).toEqual(order);
  });

  it("a problem says it blocks approval and why", () => {
    expect(out).toContain("blocks approval");
    expect(out).toContain("The name api is taken.");
  });

  it("an update draws old and new values for a screen reader too", () => {
    expect(out).toContain('<span class="sr-only">from </span>3000');
    expect(out).toContain("8080");
  });

  it("every removed app needs a choice: keep, or type the name to delete", () => {
    expect(out).toContain("Keep it, manage in panel");
    expect(out).toContain("Delete it");
    expect(out).toContain("environment variables, custom domains");
    const deleting = html(
      createElement(PlanView, {
        plan: [{ type: "app_remove", app: "old-app" }],
        choices: { "old-app": { action: "delete", typed: "" } },
        onChoice: none,
        canChoose: true,
      }),
    );
    expect(deleting).toContain("Type old-app to delete it");
  });

  it("people who can't decide see the removal options locked", () => {
    const locked = html(
      createElement(PlanView, {
        plan: [{ type: "app_remove", app: "old-app" }],
        choices: {},
        onChoice: none,
        canChoose: false,
      }),
    );
    expect(locked).toContain("<fieldset");
    expect(locked).toMatch(/<fieldset[^>]*disabled/);
  });

  it("an empty plan says it changes nothing", () => {
    expect(
      html(createElement(PlanView, { plan: [], choices: {}, onChoice: none, canChoose: false })),
    ).toContain("changes nothing");
  });
});

describe("untrusted text", () => {
  const evil = '<img src=x onerror="alert(1)"><script>alert(2)</script>';

  it("plan messages, apps and logins are escaped, never HTML", () => {
    const out = html(
      createElement(PlanView, {
        plan: [
          { type: "problem", message: evil },
          { type: "note", message: evil },
          { type: "app_create", app: evil },
        ],
        choices: {},
        onChoice: none,
        canChoose: false,
      }),
    );
    expect(out).not.toContain("<script");
    expect(out).not.toContain("<img");
    expect(out).toContain("&lt;img");
    const who = html(createElement(Who, { change: { pusherLogin: evil } }));
    expect(who).not.toContain("<img");
  });

  it("long text is cut short", () => {
    expect(clip("x".repeat(500), 100)).toHaveLength(100);
    expect(clip("a\n\n  b", 100)).toBe("a b");
    const v = describeItem({ type: "problem", message: "y".repeat(2000) });
    expect((v.detail ?? "").length).toBeLessThanOrEqual(400);
  });

  it("no approvals source file uses dangerouslySetInnerHTML or innerHTML", () => {
    for (const f of [
      "components/Changes.tsx",
      "components/ChangeDetail.tsx",
      "components/ConnectRepo.tsx",
      "components/Requested.tsx",
      "routes/Approvals.tsx",
      "routes/ApprovalDetail.tsx",
      "lib/changes.ts",
    ]) {
      expect(read(f), f).not.toMatch(/dangerouslySetInnerHTML|innerHTML/);
    }
  });
});

describe("who asked", () => {
  it("a pusher with no Modulo user is the GitHub login and says so", () => {
    expect(whoLabel({ pusherLogin: "octo" })).toEqual({ name: "octo", unmatched: true });
    const out = html(createElement(Who, { change: { pusherLogin: "octo" } }));
    expect(out).toContain("@octo");
    expect(out).toContain("not matched to a Modulo user");
  });

  it("a matched user is shown without the warning", () => {
    const out = html(
      createElement(Who, { change: { requestedByLogin: "dev1", pusherLogin: "dev1" } }),
    );
    expect(out).toContain("dev1");
    expect(out).not.toContain("not matched");
  });
});

describe("the approve flow", () => {
  const withRemoval: PlanItem[] = [
    { type: "app_remove", app: "old-app" },
    { type: "app_remove", app: "other" },
    { type: "app_deploy", app: "web" },
  ];

  it("is not complete until every removal has a choice", () => {
    expect(removalsComplete(withRemoval, {})).toBe(false);
    expect(removalsComplete(withRemoval, { "old-app": { action: "keep" } })).toBe(false);
    expect(
      removalsComplete(withRemoval, { "old-app": { action: "keep" }, other: { action: "keep" } }),
    ).toBe(true);
  });

  it("a delete needs the exact name typed", () => {
    const base = { "old-app": { action: "keep" } as const };
    expect(
      removalsComplete(withRemoval, { ...base, other: { action: "delete", typed: "othe" } }),
    ).toBe(false);
    expect(
      removalsComplete(withRemoval, { ...base, other: { action: "delete", typed: "other" } }),
    ).toBe(true);
  });

  it("sends the confirm text for deletes and keep for the rest, only for removed apps", () => {
    expect(
      removalsBody(withRemoval, {
        "old-app": { action: "delete", typed: "old-app" },
        other: { action: "keep" },
        stray: { action: "delete", typed: "stray" },
      }),
    ).toEqual({
      "old-app": { action: "delete", confirm: "old-app" },
      other: { action: "keep" },
    });
    expect(removalsBody([{ type: "app_deploy", app: "web" }], {})).toBeUndefined();
  });

  it("problems block approval and say why", () => {
    const d = canApprove({
      allowed: true,
      status: "pending",
      plan: [{ type: "problem", message: "x" }],
      choices: {},
    });
    expect(hasProblems([{ type: "problem" }])).toBe(true);
    expect(d).toEqual({ ok: false, why: "Fix the problems in the file first." });
  });

  it("only a waiting request, with a role that can approve, can be approved", () => {
    const plan: PlanItem[] = [{ type: "app_deploy", app: "web" }];
    expect(canApprove({ allowed: true, status: "pending", plan, choices: {} }).ok).toBe(true);
    expect(canApprove({ allowed: false, status: "pending", plan, choices: {} }).ok).toBe(false);
    for (const status of ["applying", "applied", "rejected", "superseded", "failed"]) {
      expect(canApprove({ allowed: true, status, plan, choices: {} }).ok, status).toBe(false);
    }
  });

  it("plan_changed and not_pending send the person back to read the request again", () => {
    expect(approveOutcome(new ApiFailure(409, "plan_changed")).kind).toBe("reload");
    expect(approveOutcome(new ApiFailure(409, "not_pending")).kind).toBe("reload");
    expect(approveOutcome(new ApiFailure(409, "plan_changed"))).toMatchObject({
      message: expect.stringContaining("changed"),
    });
  });

  it("plan_has_problems and removals_incomplete stay on the page as errors", () => {
    expect(approveOutcome(new ApiFailure(409, "plan_has_problems")).kind).toBe("error");
    expect(approveOutcome(new ApiFailure(422, "removals_incomplete")).kind).toBe("error");
    expect(approveOutcome(new TypeError("offline")).kind).toBe("error");
  });

  it("the route never approves again after a reload answer, and sends the hash on screen", () => {
    const src = read("routes/ApprovalDetail.tsx");
    // one approve call site, fired only from the button
    expect(src.match(/approve\.mutate\(/g)).toHaveLength(1);
    expect(src).toContain("planHash: v.planHash");
    expect(src).toContain("shown");
    // the reload branch does not call mutate
    const reload = src.slice(src.indexOf('o.kind === "reload"'), src.indexOf("} else {"));
    expect(reload).not.toContain("mutate(");
  });
});

const change = (over: Partial<ChangeData> = {}): ChangeData => ({
  id: "c1",
  kind: "push",
  status: "pending",
  repoFullName: "acme/shop",
  branch: "main",
  commitSha: "abcdef0123456789abcdef0123456789abcdef01",
  commitMessage: "Add the api\n\nlong body",
  requestedByLogin: "dev1",
  pusherLogin: "dev1",
  plan: [
    { type: "app_create", app: "shop-api" },
    { type: "app_deploy", app: "shop-api" },
  ],
  planHash: "a".repeat(64),
  error: null,
  createdAt: new Date().toISOString(),
  ...over,
});

const view = (c: ChangeData, extra: Record<string, unknown> = {}) =>
  html(
    createElement(ChangeDetailView, {
      change: c,
      mayApprove: true,
      choices: {},
      onChoice: none,
      onApprove: none,
      onReject: none,
      ...extra,
    }),
  );

describe("the request page by role and status", () => {
  it("an admin sees Approve and Reject on a waiting request", () => {
    const out = view(change());
    expect(out).toContain(">Approve<");
    expect(out).toContain(">Reject<");
  });

  it("a member sees the status only: no Approve, no Reject", () => {
    const out = view(change(), { mayApprove: false });
    expect(out).not.toContain(">Approve<");
    expect(out).not.toContain(">Reject<");
    expect(out).toContain("Waiting for a project admin");
  });

  it("Approve is disabled while the plan has a problem, and says why", () => {
    const out = view(change({ plan: [{ type: "problem", message: "taken" }] }));
    expect(out).toMatch(/<button[^>]*disabled[^>]*>(?:(?!<\/button>).)*Approve/s);
    expect(out).toContain("Fix the problems in the file first.");
  });

  it("Approve is disabled until every removal is chosen", () => {
    const c = change({ plan: [{ type: "app_remove", app: "old-app" }] });
    expect(view(c)).toContain("Choose what happens to each removed app.");
    const ok = view(c, { choices: { "old-app": { action: "keep" } } });
    expect(ok).not.toContain("Choose what happens to each removed app.</span>");
  });

  it("a stale plan asks to read the new one, and locks the buttons", () => {
    const out = view(change(), { stale: true, onShowNew: none });
    expect(out).toContain("Show the new plan");
    expect(out).toMatch(/<button[^>]*disabled[^>]*>(?:(?!<\/button>).)*Approve/s);
  });

  it("says what happened after a reload answer", () => {
    const out = view(change(), { notice: "The plan changed while you were looking." });
    expect(out).toContain("The plan changed while you were looking.");
  });

  it("shows applying, then applied or failed with the reason", () => {
    expect(view(change({ status: "applying" }))).toContain("Applying.");
    expect(view(change({ status: "applied", decidedByLogin: "boss" }))).toContain("Applied.");
    const failed = view(change({ status: "failed", error: "the build queue is full" }));
    expect(failed).toContain("Failed.");
    expect(failed).toContain("the build queue is full");
    // a decided request has no buttons
    expect(failed).not.toContain(">Approve<");
  });

  it("an unknown pusher is the GitHub login, marked as unmatched", () => {
    const out = view(change({ requestedByLogin: null, pusherLogin: "stranger" }));
    expect(out).toContain("@stranger");
    expect(out).toContain("not matched to a Modulo user");
  });

  it("a build, redeploy or rollback request says what it does", () => {
    const out = view(change({ kind: "rollback", plan: [], appSlug: "web", repoFullName: null }));
    expect(out).toContain("earlier deployment");
  });

  const dep = (sha: string, msg: string) => ({
    id: `d-${sha}`,
    commitSha: sha.padEnd(40, "0"),
    commitMessage: msg,
    createdAt: new Date().toISOString(),
  });

  it("shows what is live now and what the request would run", () => {
    const out = view(
      change({
        kind: "redeploy",
        plan: [],
        appSlug: "web",
        freshness: {
          live: dep("1111111", "live one"),
          source: dep("1111111", "live one"),
          outOfDate: null,
          olderThanLive: false,
        },
      }),
    );
    expect(out).toContain("Live now");
    expect(out).toContain("Would run");
    expect(out).toContain("1111111");
    expect(out).not.toContain("Out of date.");
    expect(out).not.toContain("older version");
  });

  it("an out of date request says so and cannot be approved, but can be rejected", () => {
    const out = view(
      change({
        kind: "build",
        plan: [],
        freshness: {
          live: dep("2222222", "newer"),
          source: null,
          outOfDate: "newer_live",
          olderThanLive: false,
        },
      }),
    );
    expect(out).toContain("Out of date.");
    expect(out).toContain("put older code back");
    expect(out).toMatch(/<button[^>]*disabled[^>]*>(?:(?!<\/button>).)*Approve/s);
    expect(out).not.toMatch(/<button[^>]*disabled[^>]*>(?:(?!<\/button>).)*Reject/s);
  });

  it("a rollback to an older version says so, and stays approvable", () => {
    const out = view(
      change({
        kind: "rollback",
        plan: [],
        freshness: {
          live: dep("3333333", "now"),
          source: dep("4444444", "before"),
          outOfDate: null,
          olderThanLive: true,
        },
      }),
    );
    expect(out).toContain("This goes back to an older version.");
    expect(out).not.toMatch(/<button[^>]*disabled[^>]*>(?:(?!<\/button>).)*Approve/s);
  });

  it("the redeploy text does not claim it runs what is live now", () => {
    const t = kindSentence("redeploy");
    expect(t).not.toContain("live now");
    expect(t).toContain("still the live one");
  });

  it("request_stale reloads with the server's words", () => {
    const o = approveOutcome(new ApiFailure(409, "request_stale", { message: "Closed, sorry." }));
    expect(o).toEqual({ kind: "reload", message: "Closed, sorry." });
  });

  it("titles read plainly", () => {
    expect(requestTitle({ kind: "push", repoFullName: "a/b", branch: "main" })).toBe(
      "Push to a/b@main",
    );
    expect(requestTitle({ kind: "build", appSlug: "web" })).toBe("Build web");
  });
});

describe("buttons that depend on the role", () => {
  it("people without deploy.approve get Request labels", () => {
    expect(requestLabel(false, "Build again", "Request build")).toBe("Request build");
    expect(requestLabel(true, "Build again", "Request build")).toBe("Build again");
    expect(requestLabel(false, "Redeploy", "Request redeploy")).toBe("Request redeploy");
    expect(requestLabel(false, "Promote", "Request rollback")).toBe("Request rollback");
  });

  it("the build, deployment and database screens use the labels", () => {
    expect(read("routes/AppDetail.tsx")).toContain('"Request build"');
    expect(read("routes/AppDetail.tsx")).toContain('"Request redeploy"');
    expect(read("routes/BuildDetail.tsx")).toContain('"Request build"');
    expect(read("routes/Deployments.tsx")).toContain('"Request rollback"');
    expect(read("components/DatabaseCard.tsx")).toContain("Request redeploy");
  });

  it("a 202 { requested, changeId } is recognised; a direct answer is not", () => {
    expect(requestedId({ requested: true, changeId: "abc" })).toBe("abc");
    expect(requestedId({ id: "abc" })).toBeNull();
    expect(requestedId(null)).toBeNull();
  });

  it("the three deploy hooks do not navigate on a request", () => {
    for (const f of ["components/Deployment.tsx", "routes/AppDetail.tsx"]) {
      expect(read(f), f).toContain('"requested" in');
      expect(read(f), f).toContain("Waiting for approval");
    }
  });
});

describe("fields owned by modulo.yml", () => {
  it("the branch is owned by any connected app; the rest by being written", () => {
    expect(managedKeys({ configSourceId: "s1", managedFields: ["port", "databases"] })).toEqual({
      branch: true,
      root: false,
      port: true,
      health: false,
      health_timeout: false,
      memory: false,
      cpu: false,
      read_only: false,
      databases: true,
      crates: false,
      release: false,
      release_timeout: false,
      rollback: false,
    });
    expect(Object.values(managedKeys({ configSourceId: null, managedFields: [] }))).not.toContain(
      true,
    );
    expect(Object.values(managedKeys(undefined))).not.toContain(true);
  });

  it("the settings page locks owned fields and does not send them", () => {
    const src = read("routes/AppSettings.tsx");
    expect(src).toContain("Managed by modulo.yml");
    expect(src).toContain("...(own.port ? {} :");
    expect(src).toContain("comes back on the next push");
  });

  it("a 409 managed_by_file names the fields", () => {
    const e = new ApiFailure(409, "managed_by_file", { fields: ["port", "memory"] });
    expect(errorMessage(e)).toBe(
      "port, memory are managed by modulo.yml. Change them in the file.",
    );
    expect(
      errorMessage(new ApiFailure(409, "managed_by_file", { fields: ["databases"] })),
    ).toContain("databases is managed");
    expect(errorMessage(new ApiFailure(409, "managed_by_file"))).toContain("managed by modulo.yml");
  });
});

describe("a connected repo", () => {
  const src = (over: Partial<SourceRow> = {}): SourceRow => ({
    id: "s1",
    repoFullName: "acme/shop",
    branch: "main",
    status: "ok",
    problems: [],
    lastCommitSha: "abcdef0123456789abcdef0123456789abcdef01",
    lastSyncedAt: new Date().toISOString(),
    ...over,
  });
  const card = (s: SourceRow) =>
    html(createElement(SourceCard, { source: s, onDisconnect: none, canDisconnect: true }));

  it("shows each status in words", () => {
    expect(card(src({ status: "ok" }))).toContain("OK");
    expect(card(src({ status: "waiting" }))).toContain("Waiting for the first read");
    expect(card(src({ status: "invalid" }))).toContain("Invalid");
    expect(card(src({ status: "missing" }))).toContain("No modulo.yml found");
  });

  it("shows the last commit and file problems with line numbers", () => {
    const out = card(
      src({
        status: "invalid",
        problems: ["modulo.yml: line 7: unknown key colour", "modulo.yml: not a mapping"],
      }),
    );
    expect(out).toContain("abcdef0");
    expect(out).toContain("line 7");
    expect(out).toContain("unknown key colour");
    expect(out).toContain("not a mapping");
  });

  it("file problems are text only", () => {
    const out = card(
      src({ status: "invalid", problems: ["modulo.yml: line 2: <script>x</script>"] }),
    );
    expect(out).not.toContain("<script>");
  });

  it("parses problems that arrive as strings or objects", () => {
    expect(parseProblems(["modulo.yml: line 3: bad"])).toEqual([{ line: 3, message: "bad" }]);
    expect(parseProblems([{ line: 4, message: "worse" }, 5, null])).toEqual([
      { line: 4, message: "worse" },
    ]);
    expect(parseProblems("nope")).toEqual([]);
  });

  it("the dialogs say what connecting and disconnecting do", () => {
    const code = read("components/ConnectRepo.tsx");
    expect(code).toContain("It applies straight away.");
    expect(code).toContain("with your rights as an admin");
    expect(code).toContain("Apps and their settings stay as they are.");
  });
});
