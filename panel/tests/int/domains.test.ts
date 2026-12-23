import { randomInt } from "node:crypto";
import { apps, auditLog, db, domains, githubInstallations, githubRepos, jobs } from "@server/db";
import { and, eq, like, sql } from "drizzle-orm";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { makeProject, makeUser, request, tag } from "./helpers";

const rid = () => randomInt(1_000_000, 2_000_000_000);

beforeAll(() => {
  process.env.CF_CONFIGURED = "true";
});
afterAll(() => {
  delete process.env.CF_CONFIGURED;
});

async function makeApp(projectId: string, slug = `app-${tag()}`) {
  const inst = rid();
  await db()
    .insert(githubInstallations)
    .values({ installationId: inst, accountLogin: `acct-${inst}`, accountType: "User" });
  const repoId = rid();
  await db()
    .insert(githubRepos)
    .values({
      repoId,
      installationId: inst,
      fullName: `acct/r-${repoId}`,
      private: true,
      defaultBranch: "main",
    });
  const [row] = await db()
    .insert(apps)
    .values({ projectId, slug, name: slug, repoId, productionBranch: "main", rootDir: "." })
    .returning({ id: apps.id });
  return { id: row?.id as string, slug };
}

const host = () => `www-${tag()}.example.test`;
const base = (p: string, a: string) => `/api/projects/${p}/apps/${a}/domains`;

async function setup() {
  const owner = await makeUser();
  const admin = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const project = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [viewer, "viewer"],
  ]);
  const app = await makeApp(project.id);
  return { owner, admin, viewer, outsider, project, app, url: base(project.slug, app.slug) };
}

const jobsFor = (domainId: string) =>
  db().select().from(jobs).where(sql`${jobs.payload}->>'domain_id' = ${domainId}`);

describe("domains API: permissions", () => {
  it("viewers can list but not add, check or remove; outsiders get 404", async () => {
    const s = await setup();
    const added = await request(s.admin, "POST", s.url, { hostname: host(), mode: "saas" });
    expect(added.status).toBe(201);
    const id = added.json.id as string;

    expect((await request(s.viewer, "GET", s.url)).status).toBe(200);
    const body = { hostname: host(), mode: "saas" };
    expect((await request(s.viewer, "POST", s.url, body)).status).toBe(403);
    expect((await request(s.viewer, "POST", `${s.url}/${id}/check`)).status).toBe(403);
    expect((await request(s.viewer, "DELETE", `${s.url}/${id}`)).status).toBe(403);

    // Outsider: 404 before any validation message, even for a bad body.
    expect((await request(s.outsider, "GET", s.url)).status).toBe(404);
    expect((await request(s.outsider, "POST", s.url, { hostname: "!!", mode: "x" })).status).toBe(
      404,
    );
    expect((await request(s.outsider, "POST", `${s.url}/${id}/check`)).status).toBe(404);
    expect((await request(s.outsider, "DELETE", `${s.url}/${id}`)).status).toBe(404);
    expect((await request(null, "GET", s.url)).status).toBe(401);

    // Nothing the refused calls did.
    expect(await jobsFor(id)).toHaveLength(1);
  });

  it("a developer cannot add (domain.manage is admin)", async () => {
    const s = await setup();
    const dev = await makeUser();
    const p = await makeProject([[dev, "developer"]]);
    const app = await makeApp(p.id);
    const r = await request(dev, "POST", base(p.slug, app.slug), {
      hostname: host(),
      mode: "saas",
    });
    expect(r.status).toBe(403);
    expect(s.url).toBeTruthy();
  });

  it("an app in another project is 404 even for an admin of both", async () => {
    const s = await setup();
    const other = await makeProject([[s.admin, "admin"]]);
    const foreign = await makeApp(other.id);
    const r = await request(s.admin, "POST", base(s.project.slug, foreign.slug), {
      hostname: host(),
      mode: "saas",
    });
    expect(r.status).toBe(404);
  });
});

describe("domains API: add", () => {
  it("writes the row, the domain_add job and the audit row together", async () => {
    const s = await setup();
    const name = host();
    const r = await request(s.admin, "POST", s.url, {
      hostname: `  ${name.toUpperCase()}. `,
      mode: "saas",
    });
    expect(r.status).toBe(201);
    expect(r.json.hostname).toBe(name);
    const id = r.json.id as string;

    const [row] = await db().select().from(domains).where(eq(domains.id, id));
    expect(row?.status).toBe("pending");
    expect(row?.mode).toBe("saas");
    expect(row?.projectId).toBe(s.project.id);
    expect(row?.createdBy).toBe(s.admin.id);
    const days = ((row?.deadlineAt.getTime() ?? 0) - Date.now()) / 86_400_000;
    expect(days).toBeGreaterThan(6.9);
    expect(days).toBeLessThanOrEqual(7);

    const js = await jobsFor(id);
    expect(js).toHaveLength(1);
    expect(js[0]).toMatchObject({
      type: "domain_add",
      projectId: s.project.id,
      requestedBy: s.admin.id,
      status: "queued",
      payload: { domain_id: id },
    });

    const [log] = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.action, "domain.add_requested"), eq(auditLog.target, name)));
    expect(log?.actorId).toBe(s.admin.id);
    expect(log?.projectId).toBe(s.project.id);
  });

  it("rejects bad names with a reason and writes nothing", async () => {
    const s = await setup();
    const bad = async (hostname: string, mode = "saas") =>
      request(s.admin, "POST", s.url, { hostname, mode });

    for (const h of ["platform.test", "x.platform.test", "A.B.Platform.test."]) {
      const r = await bad(h);
      expect(r.status, h).toBe(400);
      expect(r.json.reason).toBe("base_domain");
      expect(String(r.json.message)).toContain("platform.test");
    }
    const wild = await bad("*.example.test");
    expect(wild.status).toBe(400);
    expect(wild.json.reason).toBe("wildcard_not_allowed");
    for (const h of [
      "https://a.example.test",
      "a.example.test:8080",
      "1.2.3.4",
      "nodot",
      "a b.test",
    ]) {
      const r = await bad(h);
      expect(r.status, h).toBe(400);
      expect(r.json.reason).toBe("invalid");
    }
    // Zod: unknown mode, missing hostname.
    expect((await bad("a.example.test", "nope")).status).toBe(400);
    expect((await request(s.admin, "POST", s.url, { mode: "saas" })).status).toBe(400);

    const rows = await db().select().from(domains).where(eq(domains.appId, s.app.id));
    expect(rows).toHaveLength(0);
  });

  it("the database refuses a name under platform.test even if the checks above were skipped", async () => {
    const s = await setup();
    await expect(
      db()
        .insert(domains)
        .values({
          appId: s.app.id,
          projectId: s.project.id,
          hostname: "sneaky.platform.test",
          mode: "saas",
          deadlineAt: new Date(Date.now() + 1000),
        }),
    ).rejects.toThrow();
  });

  it("mode account needs a connected account (see cloudflare.test.ts)", async () => {
    const s = await setup();
    const r = await request(s.admin, "POST", s.url, {
      hostname: "*.example.test",
      mode: "account",
    });
    expect(r.status).toBe(400);
    expect(r.json.error).toBe("account_required");
  });

  it("refuses plainly when no Cloudflare token is configured", async () => {
    const s = await setup();
    delete process.env.CF_CONFIGURED;
    try {
      const r = await request(s.admin, "POST", s.url, { hostname: host(), mode: "saas" });
      expect(r.status).toBe(409);
      expect(r.json.error).toBe("cloudflare_not_configured");
      const list = await request(s.viewer, "GET", s.url);
      expect(list.json.cloudflareConfigured).toBe(false);
    } finally {
      process.env.CF_CONFIGURED = "true";
    }
  });

  it("a duplicate is 409 name_in_use and never names the holder", async () => {
    const a = await setup();
    const b = await setup();
    const name = host();
    expect((await request(a.admin, "POST", a.url, { hostname: name, mode: "saas" })).status).toBe(
      201,
    );

    // Same app, another app in the same project, and another project.
    const sibling = await makeApp(a.project.id);
    const attempts = [
      request(a.admin, "POST", a.url, { hostname: name.toUpperCase(), mode: "saas" }),
      request(a.admin, "POST", base(a.project.slug, sibling.slug), {
        hostname: name,
        mode: "saas",
      }),
      request(b.admin, "POST", b.url, { hostname: name, mode: "saas" }),
    ];
    for (const r of await Promise.all(attempts)) {
      expect(r.status).toBe(409);
      expect(r.json).toEqual({ error: "name_in_use" });
      const text = JSON.stringify(r.json);
      for (const secret of [a.project.slug, a.app.slug, sibling.slug, b.project.slug]) {
        expect(text).not.toContain(secret);
      }
    }
    // The failed attempts left no job or audit row behind.
    const [{ n } = { n: 0 }] = await db()
      .select({ n: sql<number>`count(*)::int` })
      .from(auditLog)
      .where(and(eq(auditLog.action, "domain.add_requested"), eq(auditLog.target, name)));
    expect(n).toBe(1);
    const rows = await db().select().from(domains).where(eq(domains.hostname, name));
    expect(rows).toHaveLength(1);
    expect(await jobsFor(rows[0]?.id as string)).toHaveLength(1);
  });

  it("concurrent adds of one name: exactly one wins, one job", async () => {
    const s = await setup();
    const name = host();
    const results = await Promise.all(
      Array.from({ length: 8 }, () =>
        request(s.admin, "POST", s.url, { hostname: name, mode: "saas" }),
      ),
    );
    expect(results.filter((r) => r.status === 201)).toHaveLength(1);
    expect(results.filter((r) => r.status === 409)).toHaveLength(7);
    const rows = await db().select().from(domains).where(eq(domains.hostname, name));
    expect(rows).toHaveLength(1);
    expect(await jobsFor(rows[0]?.id as string)).toHaveLength(1);
  });

  it("the 50-hostname cap is 409 limit_reached, with no row and no job", async () => {
    const s = await setup();
    const prefix = `cap-${tag()}`;
    const [{ n } = { n: 0 }] = await db()
      .select({ n: sql<number>`count(*)::int` })
      .from(domains)
      .where(eq(domains.mode, "saas"));
    const fill = Math.max(0, 50 - n);
    try {
      if (fill > 0) {
        await db()
          .insert(domains)
          .values(
            Array.from({ length: fill }, (_, i) => ({
              appId: s.app.id,
              projectId: s.project.id,
              hostname: `${prefix}-${i}.example.test`,
              mode: "saas",
              deadlineAt: new Date(Date.now() + 86_400_000),
            })),
          );
      }
      const name = host();
      const r = await request(s.admin, "POST", s.url, { hostname: name, mode: "saas" });
      expect(r.status).toBe(409);
      expect(r.json.error).toBe("limit_reached");
      expect(await db().select().from(domains).where(eq(domains.hostname, name))).toHaveLength(0);

      const list = await request(s.viewer, "GET", s.url);
      expect(list.json.used).toBe(50);
      expect(list.json.limit).toBe(50);
    } finally {
      await db()
        .delete(domains)
        .where(like(domains.hostname, `${prefix}-%`));
    }
  });

  it("refuses an app that is being deleted", async () => {
    const s = await setup();
    await db().update(apps).set({ status: "deleting" }).where(eq(apps.id, s.app.id));
    const r = await request(s.admin, "POST", s.url, { hostname: host(), mode: "saas" });
    expect(r.status).toBe(409);
    expect(r.json.error).toBe("app_deleting");
  });
});

describe("domains API: list, check, remove", () => {
  it("lists only this app's rows, with an exact set of fields", async () => {
    const s = await setup();
    const sibling = await makeApp(s.project.id);
    const mine = host();
    const mineId = (await request(s.admin, "POST", s.url, { hostname: mine, mode: "saas" })).json
      .id as string;
    await request(s.admin, "POST", base(s.project.slug, sibling.slug), {
      hostname: host(),
      mode: "saas",
    });
    await db()
      .update(domains)
      .set({
        records: [{ type: "CNAME", name: "www", value: "edge.platform.test" }],
        cfHostnameId: "cf-secret-id",
        cfZoneId: "zone-secret",
        error: "boom",
      })
      .where(eq(domains.id, mineId));

    const r = await request(s.viewer, "GET", s.url);
    expect(r.status).toBe(200);
    const list = r.json.domains as Array<Record<string, unknown>>;
    expect(list).toHaveLength(1);
    expect(Object.keys(list[0] as object).sort()).toEqual(
      [
        "createdAt",
        "deadlineAt",
        "error",
        "hostname",
        "id",
        "isPrimary",
        "lastCheckedAt",
        "mode",
        "records",
        "sslStatus",
        "status",
        "verificationStatus",
      ].sort(),
    );
    expect(list[0]?.records).toEqual([{ type: "CNAME", name: "www", value: "edge.platform.test" }]);
    expect(JSON.stringify(r.json)).not.toContain("cf-secret-id");
    expect(JSON.stringify(r.json)).not.toContain("zone-secret");
  });

  it("check queues domain_verify for a pending row and refuses a removing one", async () => {
    const s = await setup();
    const id = (await request(s.admin, "POST", s.url, { hostname: host(), mode: "saas" })).json
      .id as string;
    const r = await request(s.admin, "POST", `${s.url}/${id}/check`);
    expect(r.status).toBe(202);
    const js = await jobsFor(id);
    expect(js.map((j) => j.type).sort()).toEqual(["domain_add", "domain_verify"]);
    const verify = js.find((j) => j.type === "domain_verify");
    expect(verify).toMatchObject({ requestedBy: s.admin.id, projectId: s.project.id });
    const [log] = await db()
      .select()
      .from(auditLog)
      .where(
        and(eq(auditLog.action, "domain.check_requested"), eq(auditLog.projectId, s.project.id)),
      );
    expect(log?.actorId).toBe(s.admin.id);

    await db().update(domains).set({ status: "removing" }).where(eq(domains.id, id));
    expect((await request(s.admin, "POST", `${s.url}/${id}/check`)).status).toBe(409);
    expect((await request(s.admin, "POST", `${s.url}/${crypto.randomUUID()}/check`)).status).toBe(
      404,
    );
  });

  it("remove marks removing, queues domain_remove once and keeps the row", async () => {
    const s = await setup();
    const name = host();
    const id = (await request(s.admin, "POST", s.url, { hostname: name, mode: "saas" })).json
      .id as string;
    expect((await request(s.admin, "DELETE", `${s.url}/${id}`)).status).toBe(202);
    expect((await request(s.admin, "DELETE", `${s.url}/${id}`)).status).toBe(202);

    const [row] = await db().select().from(domains).where(eq(domains.id, id));
    expect(row?.status).toBe("removing");
    const removes = (await jobsFor(id)).filter((j) => j.type === "domain_remove");
    expect(removes).toHaveLength(1);
    expect(removes[0]?.payload).toEqual({ domain_id: id });
    const [log] = await db()
      .select()
      .from(auditLog)
      .where(and(eq(auditLog.action, "domain.remove_requested"), eq(auditLog.target, name)));
    expect(log?.actorId).toBe(s.admin.id);

    // A domain of another app (same project) cannot be reached through this app's URL.
    const sibling = await makeApp(s.project.id);
    expect(
      (await request(s.admin, "DELETE", `${base(s.project.slug, sibling.slug)}/${id}`)).status,
    ).toBe(404);
    expect((await request(s.admin, "DELETE", `${s.url}/not-a-uuid`)).status).toBe(400);
  });
});

describe("domains API: primary domain and default-address redirect", () => {
  async function activeDomain(s: Awaited<ReturnType<typeof setup>>, name = host()) {
    const id = (await request(s.admin, "POST", s.url, { hostname: name, mode: "saas" })).json
      .id as string;
    await db().update(domains).set({ status: "active" }).where(eq(domains.id, id));
    return id;
  }
  const primaryOf = async (id: string) =>
    (await db().select().from(domains).where(eq(domains.id, id)))[0]?.isPrimary;

  it("is admin-only, 404 for outsiders, and a viewer sees isPrimary and the switch", async () => {
    const s = await setup();
    const id = await activeDomain(s);
    expect((await request(s.viewer, "PUT", `${s.url}/${id}/primary`)).status).toBe(403);
    expect((await request(s.viewer, "DELETE", `${s.url}/${id}/primary`)).status).toBe(403);
    expect((await request(s.viewer, "PUT", `${s.url}-redirect`, { enabled: false })).status).toBe(
      403,
    );
    expect((await request(s.outsider, "PUT", `${s.url}/${id}/primary`)).status).toBe(404);
    expect((await request(s.outsider, "PUT", `${s.url}-redirect`, { enabled: false })).status).toBe(
      404,
    );
    expect((await request(null, "PUT", `${s.url}/${id}/primary`)).status).toBe(401);
    expect(await primaryOf(id)).toBe(false);

    expect((await request(s.admin, "PUT", `${s.url}/${id}/primary`)).status).toBe(202);
    const r = await request(s.viewer, "GET", s.url);
    expect(r.json.redirectToPrimary).toBe(true);
    expect((r.json.domains as Array<{ isPrimary: boolean }>)[0]?.isPrimary).toBe(true);
  });

  it("makes one primary, moves it, queues a route sync and audits", async () => {
    const s = await setup();
    const a = await activeDomain(s);
    const b = await activeDomain(s);
    expect((await request(s.admin, "PUT", `${s.url}/${a}/primary`)).status).toBe(202);
    expect(await primaryOf(a)).toBe(true);
    expect((await request(s.admin, "PUT", `${s.url}/${b}/primary`)).status).toBe(202);
    expect(await primaryOf(a)).toBe(false);
    expect(await primaryOf(b)).toBe(true);
    const rows = await db().select().from(domains).where(eq(domains.appId, s.app.id));
    expect(rows.filter((d) => d.isPrimary)).toHaveLength(1);

    const sync = (await jobsFor(b)).filter((j) => j.type === "domain_verify");
    expect(sync).toHaveLength(1);
    expect(sync[0]).toMatchObject({ requestedBy: s.admin.id, projectId: s.project.id });
    const [log] = await db()
      .select()
      .from(auditLog)
      .where(
        and(
          eq(auditLog.action, "domain.primary_set"),
          eq(auditLog.target, rows.find((d) => d.id === b)?.hostname ?? ""),
        ),
      );
    expect(log?.actorId).toBe(s.admin.id);

    // Clearing it.
    expect((await request(s.admin, "DELETE", `${s.url}/${b}/primary`)).status).toBe(202);
    expect(await primaryOf(b)).toBe(false);
    expect((await request(s.admin, "DELETE", `${s.url}/${b}/primary`)).status).toBe(409);
  });

  it("refuses an unverified, removing or unknown domain and one in another app", async () => {
    const s = await setup();
    const pending = (await request(s.admin, "POST", s.url, { hostname: host(), mode: "saas" })).json
      .id as string;
    expect((await request(s.admin, "PUT", `${s.url}/${pending}/primary`)).status).toBe(409);
    expect(await primaryOf(pending)).toBe(false);
    await db().update(domains).set({ status: "failed" }).where(eq(domains.id, pending));
    expect((await request(s.admin, "PUT", `${s.url}/${pending}/primary`)).status).toBe(409);
    await db().update(domains).set({ status: "removing" }).where(eq(domains.id, pending));
    expect((await request(s.admin, "PUT", `${s.url}/${pending}/primary`)).status).toBe(409);

    expect((await request(s.admin, "PUT", `${s.url}/${crypto.randomUUID()}/primary`)).status).toBe(
      404,
    );
    expect((await request(s.admin, "PUT", `${s.url}/not-a-uuid/primary`)).status).toBe(400);

    const other = await makeApp(s.project.id);
    const foreign = await activeDomain({ ...s, app: other, url: base(s.project.slug, other.slug) });
    expect((await request(s.admin, "PUT", `${s.url}/${foreign}/primary`)).status).toBe(404);
    expect(await primaryOf(foreign)).toBe(false);
    expect(await jobsFor(pending)).toHaveLength(1); // only its domain_add
  });

  it("the redirect switch validates, stores, and syncs only when a primary exists", async () => {
    const s = await setup();
    const r0 = await request(s.admin, "GET", s.url);
    expect(r0.json.redirectToPrimary).toBe(true);
    for (const bad of [{}, { enabled: "yes" }, { enabled: 1 }, { enabled: null }]) {
      expect((await request(s.admin, "PUT", `${s.url}-redirect`, bad)).status).toBe(400);
    }
    // No primary: stored, no job.
    expect((await request(s.admin, "PUT", `${s.url}-redirect`, { enabled: false })).status).toBe(
      200,
    );
    expect((await request(s.admin, "GET", s.url)).json.redirectToPrimary).toBe(false);
    const jobsBefore = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    expect(jobsBefore.filter((j) => j.type === "domain_verify")).toHaveLength(0);

    const id = await activeDomain(s);
    await request(s.admin, "PUT", `${s.url}/${id}/primary`);
    expect((await request(s.admin, "PUT", `${s.url}-redirect`, { enabled: true })).status).toBe(
      200,
    );
    expect((await request(s.admin, "GET", s.url)).json.redirectToPrimary).toBe(true);
    const verifies = (await jobsFor(id)).filter((j) => j.type === "domain_verify");
    expect(verifies).toHaveLength(2); // one from make-primary, one from the switch
  });

  it("removing the primary domain clears the flag in the same step", async () => {
    const s = await setup();
    const id = await activeDomain(s);
    await request(s.admin, "PUT", `${s.url}/${id}/primary`);
    expect((await request(s.admin, "DELETE", `${s.url}/${id}`)).status).toBe(202);
    expect(await primaryOf(id)).toBe(false);
  });
});
