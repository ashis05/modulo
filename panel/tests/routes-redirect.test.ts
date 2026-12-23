import { QueryClient } from "@tanstack/react-query";
import { createMemoryHistory, type RouterHistory } from "@tanstack/react-router";
import { describe, expect, it } from "vitest";
import {
  appQuery,
  buildsQuery,
  type DbMeta,
  dbMetaQuery,
  projectMeQuery,
  projectQuery,
} from "../src/web/lib/queries";
import { makeRouter } from "../src/web/router";

// Every row of the route map,
// run through the real route tree with a memory history and a seeded query cache, so
// `beforeLoad` redirects are checked with no fetch and no DOM.

// The cache is seeded with just the fields the redirects read.
const put = (qc: QueryClient, key: readonly unknown[], data: unknown) =>
  qc.setQueryData(key as never, data as never);

const S = "blog";
const DB = "main";
const base = `/projects/${S}/databases/${DB}`;

const DEV = [
  "project.view",
  "database.read",
  "database.write",
  "database.connect_read",
  "database.logs",
  "metrics.view",
  "backup.view",
];
const VIEWER = ["project.view", "metrics.view"];

// A redirect thrown in beforeLoad moves the history; the router then loads the new location
// (in the app, its Transitioner does that). Do the same here until the two agree.
async function settle(router: ReturnType<typeof makeRouter>, history: RouterHistory) {
  for (let i = 0; i < 6; i++) {
    await router.load();
    if (router.state.location.href === history.location.href) return;
  }
  throw new Error(`redirect loop at ${history.location.href}`);
}

type Setup = { kind?: DbMeta["kind"] | "missing" | "fails"; actions?: string[] };

async function open(url: string, { kind = "postgres", actions = DEV }: Setup = {}) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  put(qc, projectMeQuery(S).queryKey, { role: "developer", actions, minRole: {} });
  put(qc, projectQuery(S).queryKey, { slug: S, name: "Blog" });
  if (kind === "missing") put(qc, dbMetaQuery(S, DB).queryKey, null);
  else if (kind !== "fails") {
    const meta: DbMeta = { name: DB, kind, version: "18", status: "ready", readOnlyGuard: false };
    put(qc, dbMetaQuery(S, DB).queryKey, meta);
  }
  const history = createMemoryHistory({ initialEntries: [url] });
  const router = makeRouter({
    history,
    queryClient: qc,
    isServer: false,
    scrollRestoration: false,
    origin: "http://localhost",
  });
  await settle(router, history);
  return { router, history, qc, at: router.state.location };
}
const landing = async (url: string, setup?: Setup) => {
  const r = await open(url, setup);
  return {
    path: r.at.pathname,
    search: (r.router.state.matches.at(-1)?.search ?? {}) as Record<string, unknown>,
    entries: r.history.length,
  };
};

describe("database URLs: the old ?tab= and the bare URL", () => {
  const rows: [string, string, string][] = [
    // old search, Postgres lands on, Redis lands on
    ["", "tables", "keys"],
    ["?tab=", "tables", "keys"],
    ["?tab=tables", "tables", "keys"],
    ["?tab=console", "console", "keys"],
    ["?tab=keys", "tables", "keys"],
    ["?tab=connect", "connect", "connect"],
    ["?tab=logs", "logs", "logs"],
    ["?tab=metrics", "metrics", "metrics"],
    ["?tab=backups", "backups", "backups"],
    ["?tab=foo", "tables", "keys"],
    ["?tab=TABLES", "tables", "keys"],
  ];
  for (const [q, pg, rd] of rows) {
    it(`${base}${q || " (bare)"} lands on ${pg} (Postgres) and ${rd} (Redis), replacing the entry`, async () => {
      const a = await landing(`${base}${q}`, { kind: "postgres" });
      expect(a.path).toBe(`${base}/${pg}`);
      expect(a.entries).toBe(1); // replace: Back does not bounce
      const b = await landing(`${base}${q}`, { kind: "redis" });
      expect(b.path).toBe(`${base}/${rd}`);
    });
  }

  it("keeps from and to on /logs only", async () => {
    const a = await landing(`${base}?tab=logs&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z`);
    expect(a.path).toBe(`${base}/logs`);
    expect(a.search).toEqual({ from: "2026-01-01T00:00:00Z", to: "2026-01-01T01:00:00Z" });
    const b = await landing(`${base}?tab=metrics&from=x&to=y`);
    expect(b.path).toBe(`${base}/metrics`);
    expect(b.search).toEqual({});
    const c = await landing(`${base}?from=x&to=y`); // no tab: dropped
    expect(c.search).toEqual({});
  });

  it("a 41-character from does not crash: it is dropped", async () => {
    const a = await landing(`${base}?tab=logs&from=${"x".repeat(41)}`);
    expect(a.path).toBe(`${base}/logs`);
    expect(a.search.from).toBeUndefined();
  });

  it("a viewer on the bare URL lands on Metrics; with an explicit tab they keep it (a locked page explains)", async () => {
    expect((await landing(base, { actions: VIEWER })).path).toBe(`${base}/metrics`);
    expect((await landing(`${base}?tab=logs`, { actions: VIEWER })).path).toBe(`${base}/logs`);
    expect((await landing(`${base}?tab=console`, { actions: VIEWER })).path).toBe(
      `${base}/console`,
    );
  });

  it("no such database, or a failed meta request: no redirect, the layout explains", async () => {
    expect((await landing(`${base}?tab=console`, { kind: "missing" })).path).toBe(base);
    expect((await landing(base, { kind: "fails" })).path).toBe(base);
  });

  it("a section the kind lacks, typed in the URL, goes to the kind's own", async () => {
    expect((await landing(`${base}/keys`, { kind: "postgres" })).path).toBe(`${base}/tables`);
    expect((await landing(`${base}/tables`, { kind: "redis" })).path).toBe(`${base}/keys`);
    expect((await landing(`${base}/console`, { kind: "redis" })).path).toBe(`${base}/keys`);
    // the right kind stays put
    expect((await landing(`${base}/console`, { kind: "postgres" })).path).toBe(`${base}/console`);
    expect((await landing(`${base}/keys`, { kind: "redis" })).path).toBe(`${base}/keys`);
    expect((await landing(`${base}/access`, { kind: "redis" })).path).toBe(`${base}/access`);
  });

  it("an unknown sub-path is a not-found page inside the database layout", async () => {
    const r = await open(`${base}/nope`);
    expect(r.at.pathname).toBe(`${base}/nope`);
    // fuzzy match: the deepest route that matched is the database layout, so its sidebar stays
    expect(r.router.state.matches.at(-1)?.routeId).toBe("/shell/projects/$slug/databases/$db");
  });
});

describe("/apps/$app/build", () => {
  // The old "latest build" link: it opens the builds list now, whatever the cache holds.
  it("goes to the builds list, replacing the entry", async () => {
    const history = createMemoryHistory({ initialEntries: [`/projects/${S}/apps/web/build`] });
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    put(qc, projectMeQuery(S).queryKey, { role: "developer", actions: DEV, minRole: {} });
    put(qc, projectQuery(S).queryKey, { slug: S, name: "Blog" });
    put(qc, appQuery(S, "web").queryKey, { slug: "web" });
    put(qc, buildsQuery(S, "web").queryKey, { builds: [] });
    const router = makeRouter({
      history,
      queryClient: qc,
      isServer: false,
      scrollRestoration: false,
      origin: "http://localhost",
    });
    await settle(router, history);
    expect(router.state.location.pathname).toBe(`/projects/${S}/apps/web/builds`);
    expect(history.length).toBe(1);
  });
});

describe("the other paths keep working", () => {
  it("/apps/new is the new-app page, not an app called new", async () => {
    const r = await open(`/projects/${S}/apps/new`);
    const ids = r.router.state.matches.map((m) => m.routeId);
    expect(ids.some((i) => i.endsWith("/apps/new"))).toBe(true);
    expect(ids.some((i) => i.includes("$app"))).toBe(false);
  });
  it("an app's path children, the project's pages and the shell pages are unchanged", async () => {
    for (const p of [
      `/projects/${S}/apps/web/deployments`,
      `/projects/${S}/apps/web/logs`,
      `/projects/${S}/apps/web/env`,
      `/projects/${S}/backups`,
      `/projects/${S}/members`,
      `/projects/${S}/audit`,
      `/projects/${S}/cloudflare`,
      `/projects/${S}/settings`,
      `/projects/${S}/databases`,
      "/projects",
      "/projects/new",
      "/account",
      "/admin/platform",
      "/admin/access",
      "/admin/system-backup",
      "/admin/audit",
    ]) {
      expect((await landing(p)).path).toBe(p);
    }
  });
  it("/ goes to /projects", async () => {
    expect((await landing("/")).path).toBe("/projects");
  });
  it("/signin and /refused search params survive, and bad ones fall back", async () => {
    expect((await landing("/signin?reason=expired")).search).toEqual({ reason: "expired" });
    expect((await landing("/signin?reason=denied")).search).toEqual({});
    expect((await landing("/refused?error=not_allowlisted")).search).toEqual({
      error: "not_allowlisted",
    });
  });
});
