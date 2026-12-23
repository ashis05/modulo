import { api } from "@server/app";
import { ACTIONS, type Action, allowed, MIN_ROLE, ROLES } from "@server/permissions";
import { describe, expect, it } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

// Every project route and the action it demands. Bodies and ids are invalid
// on purpose: a caller who passes the permission check gets 400 (or 200 for
// reads) and nothing is changed; a caller who fails gets 403 or 404 first.
const NOBODY = "00000000-0000-0000-0000-000000000000";
type RouteSpec = { method: string; path: string; action: Action; body?: unknown };

// Observability routes, for an app and for a database. The action follows the
// target: an app's logs are logs.view, a database's logs and tail are database.logs,
// metrics and crash facts are metrics.view for both. Bad slugs and ids make the
// request a 400 once the permission check has passed, so nothing is created.
const obsRoutes = (base: string, logs: Action): RouteSpec[] => [
  { method: "POST", path: `${base}/logs/query`, action: logs, body: {} },
  { method: "GET", path: `${base}/logs/query/not-a-uuid`, action: logs },
  { method: "DELETE", path: `${base}/logs/query/not-a-uuid`, action: logs },
  { method: "POST", path: `${base}/metrics/query`, action: "metrics.view", body: {} },
  { method: "GET", path: `${base}/metrics/query/not-a-uuid`, action: "metrics.view" },
  { method: "DELETE", path: `${base}/metrics/query/not-a-uuid`, action: "metrics.view" },
  { method: "POST", path: `${base}/logs/tail`, action: logs },
  { method: "GET", path: `${base}/logs/tail/not-a-uuid/stream`, action: logs },
  { method: "DELETE", path: `${base}/logs/tail/not-a-uuid`, action: logs },
  { method: "GET", path: `${base}/crashes`, action: "metrics.view" },
];

const PROJECT_ROUTES: RouteSpec[] = [
  ...obsRoutes("/api/projects/:slug/apps/Bad_App", "logs.view"),
  ...obsRoutes("/api/projects/:slug/databases/BadDb", "database.logs"),
  // SQL dump download.
  { method: "POST", path: "/api/projects/:slug/databases/BadDb/dumps", action: "database.dump" },
  {
    method: "GET",
    path: "/api/projects/:slug/databases/BadDb/dumps/not-a-uuid",
    action: "database.dump",
  },
  {
    method: "GET",
    path: "/api/projects/:slug/databases/BadDb/dumps/not-a-uuid/file",
    action: "database.dump",
  },
  // crates and the crate file browser.
  { method: "GET", path: "/api/projects/:slug/crates", action: "crate.view" },
  { method: "GET", path: "/api/projects/:slug/crates/options", action: "crate.view" },
  { method: "POST", path: "/api/projects/:slug/crates", action: "crate.add", body: {} },
  { method: "GET", path: "/api/projects/:slug/crates/BadCrate", action: "crate.view" },
  { method: "POST", path: "/api/projects/:slug/crates/BadCrate/retry", action: "crate.add" },
  {
    method: "PATCH",
    path: "/api/projects/:slug/crates/BadCrate/quota",
    action: "crate.quota",
    body: {},
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/crates/BadCrate",
    action: "crate.delete",
    body: {},
  },
  {
    method: "PUT",
    path: "/api/projects/:slug/crates/BadCrate/links/Bad_App",
    action: "crate.link",
    body: {},
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/crates/BadCrate/links/Bad_App",
    action: "crate.link",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/crates/BadCrate/links/Bad_App/rotate",
    action: "crate.rotate",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/crates/BadCrate/redeploy-linked",
    action: "crate.link",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/crates/BadCrate/browse/read",
    action: "crate.browse",
    body: {},
  },
  {
    method: "POST",
    path: "/api/projects/:slug/crates/BadCrate/browse/write",
    action: "crate.upload",
    body: {},
  },
  {
    method: "GET",
    path: "/api/projects/:slug/crates/BadCrate/browse/requests/not-a-uuid",
    action: "crate.browse",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/crates/BadCrate/browse/requests/not-a-uuid/cancel",
    action: "crate.browse",
  },
  // change requests and connected repos.
  { method: "GET", path: "/api/projects/:slug/changes", action: "project.view" },
  { method: "GET", path: "/api/projects/:slug/changes/not-a-uuid", action: "project.view" },
  {
    method: "POST",
    path: "/api/projects/:slug/changes/not-a-uuid/approve",
    action: "deploy.approve",
    body: {},
  },
  {
    method: "POST",
    path: "/api/projects/:slug/changes/not-a-uuid/reject",
    action: "deploy.approve",
  },
  { method: "GET", path: "/api/projects/:slug/config-sources", action: "project.view" },
  { method: "POST", path: "/api/projects/:slug/config-sources", action: "app.manage", body: {} },
  {
    method: "DELETE",
    path: "/api/projects/:slug/config-sources/not-a-uuid",
    action: "app.manage",
  },
  { method: "GET", path: "/api/projects/:slug", action: "project.view" },
  { method: "GET", path: "/api/projects/:slug/me", action: "project.view" },
  { method: "GET", path: "/api/projects/:slug/members", action: "project.view" },
  { method: "GET", path: "/api/projects/:slug/agent-health", action: "project.view" },
  { method: "PATCH", path: "/api/projects/:slug", action: "project.rename", body: {} },
  { method: "DELETE", path: "/api/projects/:slug", action: "project.delete", body: {} },
  {
    method: "PATCH",
    path: "/api/projects/:slug/members/not-a-uuid",
    action: "member.manage",
    body: { role: "viewer" },
  },
  { method: "DELETE", path: "/api/projects/:slug/members/not-a-uuid", action: "member.manage" },
  { method: "GET", path: "/api/projects/:slug/invites", action: "member.manage" },
  { method: "POST", path: "/api/projects/:slug/invites", action: "member.manage", body: {} },
  { method: "DELETE", path: "/api/projects/:slug/invites/not-a-uuid", action: "member.manage" },
  { method: "GET", path: "/api/projects/:slug/audit", action: "member.manage" },
  { method: "GET", path: "/api/projects/:slug/github/repos", action: "app.manage" },
  { method: "GET", path: "/api/projects/:slug/apps", action: "project.view" },
  { method: "POST", path: "/api/projects/:slug/apps", action: "app.manage", body: {} },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App", action: "project.view" },
  { method: "PATCH", path: "/api/projects/:slug/apps/Bad_App", action: "app.manage", body: {} },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/builds", action: "project.view" },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/builds",
    action: "deploy.trigger",
    body: {},
  },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/builds/not-a-uuid",
    action: "project.view",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/builds/not-a-uuid/cancel",
    action: "deploy.approve",
  },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/builds/not-a-uuid/logs",
    action: "project.view",
  },
  // env vars (sealed; see env.test.ts). "1BAD" is an invalid name, so nothing is touched.
  { method: "GET", path: "/api/projects/:slug/env", action: "project.view" },
  { method: "PUT", path: "/api/projects/:slug/env", action: "env.edit", body: {} },
  { method: "DELETE", path: "/api/projects/:slug/env/1BAD", action: "env.edit" },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/env", action: "project.view" },
  { method: "PUT", path: "/api/projects/:slug/apps/Bad_App/env", action: "env.edit", body: {} },
  { method: "DELETE", path: "/api/projects/:slug/apps/Bad_App/env/1BAD", action: "env.edit" },
  // deployments
  { method: "DELETE", path: "/api/projects/:slug/apps/Bad_App", action: "app.manage", body: {} },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/deployments", action: "project.view" },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/deployments",
    action: "deploy.trigger",
    body: {},
  },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/deployments/not-a-uuid",
    action: "project.view",
  },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/deployments/not-a-uuid/logs",
    action: "project.view",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/deployments/not-a-uuid/promote",
    action: "deploy.trigger",
  },
  // domains. Invalid body and ids: nothing is touched.
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/domains", action: "project.view" },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/domains",
    action: "domain.manage",
    body: {},
  },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/domains/not-a-uuid/check",
    action: "domain.manage",
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/apps/Bad_App/domains/not-a-uuid",
    action: "domain.manage",
  },
  // primary domain and the default-address redirect. Invalid ids and bodies: nothing is touched.
  {
    method: "PUT",
    path: "/api/projects/:slug/apps/Bad_App/domains/not-a-uuid/primary",
    action: "domain.manage",
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/apps/Bad_App/domains/not-a-uuid/primary",
    action: "domain.manage",
  },
  {
    method: "PUT",
    path: "/api/projects/:slug/apps/Bad_App/domains-redirect",
    action: "domain.manage",
    body: {},
  },
  // backup target. Invalid bodies: nothing is touched, nothing is queued.
  { method: "GET", path: "/api/projects/:slug/backup-target", action: "backup.view" },
  { method: "PUT", path: "/api/projects/:slug/backup-target", action: "backup.manage", body: {} },
  {
    method: "DELETE",
    path: "/api/projects/:slug/backup-target",
    action: "backup.manage",
    body: {},
  },
  { method: "POST", path: "/api/projects/:slug/backup-target/test", action: "backup.manage" },
  // Cloudflare accounts. Invalid bodies and ids: nothing is touched.
  { method: "GET", path: "/api/projects/:slug/cloudflare-accounts", action: "cloudflare.manage" },
  {
    method: "POST",
    path: "/api/projects/:slug/cloudflare-accounts",
    action: "cloudflare.manage",
    body: {},
  },
  {
    method: "PATCH",
    path: "/api/projects/:slug/cloudflare-accounts/not-a-uuid",
    action: "cloudflare.manage",
    body: {},
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/cloudflare-accounts/not-a-uuid",
    action: "cloudflare.manage",
    body: {},
  },
  // managed databases ("BadDb" is an invalid name, so nothing is touched).
  { method: "GET", path: "/api/projects/:slug/databases", action: "project.view" },
  { method: "GET", path: "/api/projects/:slug/databases/options", action: "project.view" },
  { method: "POST", path: "/api/projects/:slug/databases", action: "database.add", body: {} },
  { method: "POST", path: "/api/projects/:slug/databases/BadDb/retry", action: "database.add" },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/restart",
    action: "database.restart",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/rotate-password",
    action: "database.rotate",
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/databases/BadDb",
    action: "database.delete",
    body: {},
  },
  {
    method: "PUT",
    path: "/api/projects/:slug/databases/BadDb/links/Bad_App",
    action: "database.link",
    body: {},
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/databases/BadDb/links/Bad_App",
    action: "database.link",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/redeploy-linked",
    action: "database.link",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/browse/read",
    action: "database.read",
    body: {},
  },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/browse/write",
    action: "database.write",
    body: {},
  },
  {
    method: "GET",
    path: "/api/projects/:slug/databases/BadDb/browse/requests/not-a-uuid",
    action: "database.read",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/browse/requests/not-a-uuid/cancel",
    action: "database.read",
  },
  // DESKTOP: the handlers also check connect_write and access_manage per row.
  {
    method: "GET",
    path: "/api/projects/:slug/databases/BadDb/access",
    action: "database.connect_read",
  },
  {
    method: "PUT",
    path: "/api/projects/:slug/databases/BadDb/access/login",
    action: "database.connect_read",
    body: {},
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/databases/BadDb/access/login",
    action: "database.connect_read",
  },
  {
    method: "POST",
    path: "/api/projects/:slug/databases/BadDb/access/windows",
    action: "database.connect_read",
    body: {},
  },
  {
    method: "GET",
    path: "/api/projects/:slug/databases/BadDb/access/windows/not-a-uuid",
    action: "database.connect_read",
  },
  {
    method: "DELETE",
    path: "/api/projects/:slug/databases/BadDb/access/windows/not-a-uuid",
    action: "database.connect_read",
  },
  // Backups: the target routes and "Back up now". The bad db
  // slug makes "Back up now" a 400 once the permission check has passed.
  { method: "GET", path: "/api/projects/:slug/backup-target", action: "backup.view" },
  { method: "PUT", path: "/api/projects/:slug/backup-target", action: "backup.manage", body: {} },
  {
    method: "DELETE",
    path: "/api/projects/:slug/backup-target",
    action: "backup.manage",
    body: {},
  },
  { method: "POST", path: "/api/projects/:slug/backup-target/test", action: "backup.manage" },
  { method: "POST", path: "/api/projects/:slug/databases/BadDb/backups", action: "backup.manage" },
  // The list, restore (the bad body is a 400 once the permission check has passed) and progress.
  { method: "GET", path: "/api/projects/:slug/databases/BadDb/backups", action: "backup.view" },
  { method: "GET", path: "/api/projects/:slug/backups", action: "backup.view" },
  {
    method: "POST",
    path: "/api/projects/:slug/backups/restore",
    action: "backup.restore",
    body: {},
  },
  { method: "GET", path: "/api/projects/:slug/restores/not-a-uuid", action: "backup.view" },
  // Applied migrations, release runs, snapshots and the two rollback actions.
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/migrations/applied",
    action: "database.read",
  },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/migrations/applied/requests/not-a-uuid",
    action: "database.read",
  },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/releases", action: "project.view" },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/releases/not-a-uuid",
    action: "project.view",
  },
  {
    method: "GET",
    path: "/api/projects/:slug/apps/Bad_App/releases/not-a-uuid/log",
    action: "project.view",
  },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/release-state", action: "project.view" },
  { method: "GET", path: "/api/projects/:slug/apps/Bad_App/snapshots", action: "project.view" },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/releases/rollback",
    action: "deploy.trigger",
    body: {},
  },
  {
    method: "POST",
    path: "/api/projects/:slug/apps/Bad_App/releases/restore",
    action: "deploy.trigger",
    body: {},
  },
  { method: "GET", path: "/api/projects/:slug/migrations", action: "project.view" },
];

// Routes that don't belong to a project: no slug, so no role check.
const OTHER_ROUTES = [
  "GET /api/health",
  // Open route: the HMAC signature is its only authentication (webhook.test.ts).
  "POST /api/github/webhook",
  // Open route: browsers send CSP violation reports without a session (tests/headers.test.ts).
  "POST /api/csp-report",
  "GET /api/github/install-url",
  "GET /api/me",
  "GET /api/instance", // instance.test.ts
  "PATCH /api/me",
  "GET /api/me/sessions", // sessions.test.ts
  "POST /api/me/sessions/revoke-all",
  "DELETE /api/me/sessions/:id",
  "GET /api/projects",
  "POST /api/projects",
  "GET /api/admin/access-rules",
  "POST /api/admin/access-rules",
  "DELETE /api/admin/access-rules/:id",
  "GET /api/admin/audit",
  "GET /api/admin/users", // platform roles
  "PUT /api/admin/users/:id/role",
  "GET /api/admin/users/:id/sessions", // sessions
  "POST /api/admin/users/:id/sessions/revoke",
  "GET /api/admin/platform", // platform.test.ts
  "POST /api/admin/platform/prune",
  "GET /api/admin/system-backup", // system-backup.test.ts
  "PUT /api/admin/system-backup",
  "POST /api/admin/system-backup/test",
  "POST /api/admin/system-backup/run",
  "POST /api/admin/databases/:id/rename", // admin-moves.test.ts
  "POST /api/admin/cloudflare-accounts/:id/rename-tunnel",
  "POST /api/admin/backups/prefix-move",
  "GET /api/platform/agent-key", // DESKTOP: the agent's public key
  "GET /api/auth/*",
  "POST /api/auth/*",
];

// The key as the router registers it: concrete ids go back to their param.
const generic = (path: string) =>
  path
    .replace("/members/not-a-uuid", "/members/:userId")
    .replace("/invites/not-a-uuid", "/invites/:id")
    .replace("/apps/Bad_App", "/apps/:app")
    .replace("/builds/not-a-uuid", "/builds/:id")
    .replace("/releases/not-a-uuid", "/releases/:id")
    .replace("/env/1BAD", "/env/:key")
    .replace("/deployments/not-a-uuid", "/deployments/:id")
    .replace("/domains/not-a-uuid", "/domains/:id")
    .replace("/cloudflare-accounts/not-a-uuid", "/cloudflare-accounts/:id")
    .replace("/databases/BadDb", "/databases/:db")
    .replace("/crates/BadCrate", "/crates/:crate")
    .replace("/links/Bad_App", "/links/:app")
    .replace("/requests/not-a-uuid", "/requests/:id")
    .replace("/changes/not-a-uuid", "/changes/:id")
    .replace("/config-sources/not-a-uuid", "/config-sources/:id")
    .replace("/dumps/not-a-uuid", "/dumps/:id")
    .replace("/restores/not-a-uuid", "/restores/:id")
    .replace("/query/not-a-uuid", "/query/:id")
    .replace("/tail/not-a-uuid", "/tail/:id")
    .replace("/windows/not-a-uuid", "/windows/:wid");

describe("route table is complete", () => {
  it("covers every route the app registers", () => {
    const known = new Set([
      ...PROJECT_ROUTES.map((r) => `${r.method} ${generic(r.path)}`),
      ...OTHER_ROUTES,
    ]);
    const actual = api.routes.filter((r) => r.method !== "ALL").map((r) => `${r.method} ${r.path}`);
    // A route added without an entry above fails here.
    expect(actual.filter((r) => !known.has(r))).toEqual([]);
    // And an entry for a route that no longer exists is stale.
    expect([...known].filter((k) => !actual.includes(k))).toEqual([]);
  });

  it("lists the actions that have no route yet", () => {
    // Actions without a route yet. Adding a route for one means adding it to the table.
    const used = new Set(PROJECT_ROUTES.map((r) => r.action));
    const future: Action[] = ACTIONS.filter((a) => !used.has(a));
    expect(future.sort()).toEqual(
      [
        "database.connect_write",
        "database.access_manage",
        "project.transfer",
        // Checked inside POST .../browse/write for a delete op (same route as crate.upload);
        // tests/int/crate-browser.test.ts covers it.
        "crate.delete_object",
      ].sort(),
    );
  });
});

describe("project routes, every role", () => {
  it("answers each role as the permission table says", async () => {
    const people = await Promise.all(ROLES.map(async (r) => [r, await makeUser()] as const));
    const outsider = await makeUser();
    const admin = await makeUser({ admin: true });
    const project = await makeProject(people.map(([r, u]) => [u, r]));

    for (const route of PROJECT_ROUTES) {
      const path = route.path.replace(":slug", project.slug);
      const label = `${route.method} ${route.path}`;

      for (const [role, user] of people) {
        const res = await request(user, route.method, path, route.body);
        if (allowed(role, false, route.action)) {
          expect([403, 404], `${role} ${label}`).not.toContain(res.status);
        } else {
          expect(res.status, `${role} ${label}`).toBe(403);
          expect(res.json, `${role} ${label}`).toEqual({
            error: "forbidden",
            needs: MIN_ROLE[route.action],
          });
        }
      }

      // Not a member: 404, so project names don't leak.
      expect((await request(outsider, route.method, path, route.body)).status, label).toBe(404);
      // Platform admin who isn't a member: passes every check.
      expect([403, 404], `platform admin ${label}`).not.toContain(
        (await request(admin, route.method, path, route.body)).status,
      );
      // No session at all.
      expect((await request(null, route.method, path, route.body)).status, label).toBe(401);
    }
  });

  it("returns 404 for a project that doesn't exist", async () => {
    const u = await makeUser();
    expect((await request(u, "GET", "/api/projects/no-such-project")).status).toBe(404);
  });

  it("lets a platform admin see a project they aren't in", async () => {
    const owner = await makeUser();
    const admin = await makeUser({ admin: true });
    const stranger = await makeUser();
    const project = await makeProject([[owner, "owner"]]);

    const list = await request(admin, "GET", "/api/projects");
    const found = (list.json.projects as Array<{ slug: string; role: string | null }>).find(
      (p) => p.slug === project.slug,
    );
    expect(found?.role).toBeNull();
    const one = await request(admin, "GET", `/api/projects/${project.slug}`);
    expect(one.status).toBe(200);
    expect(one.json.actions).toEqual(ACTIONS);

    const strangerList = await request(stranger, "GET", "/api/projects");
    expect(
      (strangerList.json.projects as Array<{ slug: string }>).some((p) => p.slug === project.slug),
    ).toBe(false);
  });
});

describe("non-project routes", () => {
  it("refuse a non-admin on every admin route", async () => {
    const u = await makeUser();
    expect((await request(u, "GET", "/api/admin/access-rules")).status).toBe(403);
    expect(
      (
        await request(u, "POST", "/api/admin/access-rules", {
          kind: "allow",
          matchType: "github_login",
          value: "x",
        })
      ).status,
    ).toBe(403);
    expect((await request(u, "DELETE", `/api/admin/access-rules/${NOBODY}`)).status).toBe(403);
    expect((await request(u, "GET", "/api/admin/audit")).status).toBe(403);
    expect((await request(u, "GET", `/api/admin/users/${NOBODY}/sessions`)).status).toBe(403);
    expect((await request(u, "POST", `/api/admin/users/${NOBODY}/sessions/revoke`)).status).toBe(
      403,
    );
    expect((await request(u, "GET", "/api/admin/platform")).status).toBe(403);
    expect((await request(u, "POST", "/api/admin/platform/prune")).status).toBe(403);
  });

  it("need a session", async () => {
    expect((await request(null, "GET", "/api/me")).status).toBe(401);
    expect((await request(null, "GET", "/api/projects")).status).toBe(401);
    expect((await request(null, "GET", "/api/health")).status).toBe(200);
  });
});
