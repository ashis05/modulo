import { randomInt } from "node:crypto";
import {
  apps,
  auditLog,
  builds,
  databaseLinks,
  databases,
  db,
  deployments,
  envVars,
  githubInstallations,
  githubRepos,
  platformKeys,
} from "@server/db";
import { AGENT_KEY_NAME, resetKeyCache } from "@server/seal";
import { and, eq, inArray, sql } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request, tag } from "./helpers";

const rid = () => randomInt(1_000_000, 2_000_000_000);

// The "agent's" keypair for these tests. The row is replaced, never removed,
// except in the one test that checks the 503.
let kp: { publicKey: Uint8Array; privateKey: Uint8Array };

async function publishKey() {
  await db()
    .insert(platformKeys)
    .values({ name: AGENT_KEY_NAME, keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) })
    .onConflictDoUpdate({
      target: platformKeys.name,
      set: { keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) },
    });
  resetKeyCache();
}

beforeAll(async () => {
  await sodium.ready;
  kp = sodium.crypto_box_keypair();
});
beforeEach(publishKey);
// Databases are counted platform-wide (limit 12), so each test removes the ones it made.
const madeDbs: string[] = [];
afterEach(async () => {
  vi.restoreAllMocks();
  if (madeDbs.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, madeDbs.splice(0)));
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

async function markLive(appId: string) {
  const [b] = await db()
    .insert(builds)
    .values({ appId, trigger: "manual", status: "succeeded" })
    .returning({ id: builds.id });
  const [d] = await db()
    .insert(deployments)
    .values({
      appId,
      buildId: b?.id as string,
      trigger: "manual",
      status: "live",
      imageRef: "127.0.0.1:5000/x/y:z",
    })
    .returning({ id: deployments.id });
  await db()
    .update(apps)
    .set({ currentDeploymentId: d?.id as string })
    .where(eq(apps.id, appId));
}

const open = (sealed: Buffer) =>
  sodium.to_string(sodium.crypto_box_seal_open(sealed, kp.publicKey, kp.privateKey));

describe("env var API", () => {
  it("viewers can list keys but not write; developers can write", async () => {
    const viewer = await makeUser();
    const dev = await makeUser();
    const project = await makeProject([
      [viewer, "viewer"],
      [dev, "developer"],
    ]);
    const app = await makeApp(project.id);
    const base = `/api/projects/${project.slug}/apps/${app.slug}/env`;

    const denied = await request(viewer, "PUT", base, { vars: [{ key: "A", value: "x" }] });
    expect(denied.status).toBe(403);
    expect(
      (
        await request(viewer, "PUT", `/api/projects/${project.slug}/env`, {
          vars: [{ key: "A", value: "x" }],
        })
      ).status,
    ).toBe(403);
    expect((await request(viewer, "DELETE", `${base}/A`)).status).toBe(403);
    expect((await request(viewer, "GET", base)).status).toBe(200);
    expect((await request(viewer, "GET", `/api/projects/${project.slug}/env`)).status).toBe(200);

    expect((await request(dev, "PUT", base, { vars: [{ key: "A", value: "x" }] })).status).toBe(
      200,
    );
    // Not a member at all: the project doesn't exist for them.
    const stranger = await makeUser();
    expect((await request(stranger, "GET", base)).status).toBe(404);
    expect((await request(null, "GET", base)).status).toBe(401);
  });

  it("never returns a value or the sealed bytes, and stores a real sealed box", async () => {
    const dev = await makeUser();
    const project = await makeProject([[dev, "developer"]]);
    const app = await makeApp(project.id);
    const secret = `plain-${tag()}-${tag()}`;

    const put = await request(dev, "PUT", `/api/projects/${project.slug}/apps/${app.slug}/env`, {
      vars: [{ key: "DATABASE_URL", value: secret }],
    });
    expect(put.status).toBe(200);
    await request(dev, "PUT", `/api/projects/${project.slug}/env`, {
      vars: [{ key: "SHARED", value: secret }],
    });

    const [row] = await db()
      .select()
      .from(envVars)
      .where(and(eq(envVars.appId, app.id), eq(envVars.key, "DATABASE_URL")));
    expect(row).toBeDefined();
    const sealed = row?.sealedValue as Buffer;
    expect(sealed.includes(Buffer.from(secret))).toBe(false);
    expect(open(sealed)).toBe(secret);
    expect(row?.keyId).toBe("testkey1");

    const bodies = [
      put.json,
      (await request(dev, "GET", `/api/projects/${project.slug}/apps/${app.slug}/env`)).json,
      (await request(dev, "GET", `/api/projects/${project.slug}/env`)).json,
    ].map((j) => JSON.stringify(j));
    const forms = [
      secret,
      sealed.toString("base64"),
      sealed.toString("hex"),
      sealed.toString("base64url"),
      JSON.stringify(sealed.toJSON()),
    ];
    for (const b of bodies) for (const f of forms) expect(b).not.toContain(f);

    const list = await request(dev, "GET", `/api/projects/${project.slug}/apps/${app.slug}/env`);
    for (const v of list.json.vars as Array<Record<string, unknown>>) {
      expect(Object.keys(v).sort()).toEqual(["key", "scope", "set", "updatedAt", "updatedBy"]);
      expect(v.set).toBe(true);
    }
  });

  it("keeps a project var and an app var of the same key, and replaces on repeat", async () => {
    const dev = await makeUser();
    const project = await makeProject([[dev, "developer"]]);
    const app = await makeApp(project.id);
    const other = await makeApp(project.id);
    const pBase = `/api/projects/${project.slug}/env`;
    const aBase = `/api/projects/${project.slug}/apps/${app.slug}/env`;

    await request(dev, "PUT", pBase, {
      vars: [
        { key: "A", value: "project-1" },
        { key: "ONLY_P", value: "p" },
      ],
    });
    await request(dev, "PUT", aBase, { vars: [{ key: "A", value: "app-2" }] });
    await request(dev, "PUT", aBase, { vars: [{ key: "A", value: "app-3" }] }); // replace

    const list = await request(dev, "GET", aBase);
    const vars = list.json.vars as Array<{ key: string; scope: string }>;
    expect(
      vars
        .filter((v) => v.key === "A")
        .map((v) => v.scope)
        .sort(),
    ).toEqual(["app", "project"]);
    expect(vars.map((v) => v.key)).toContain("ONLY_P");
    // The other app inherits the project row and has no app-level A.
    const otherList = (
      await request(dev, "GET", `/api/projects/${project.slug}/apps/${other.slug}/env`)
    ).json.vars as Array<{ key: string; scope: string }>;
    expect(otherList.filter((v) => v.key === "A").map((v) => v.scope)).toEqual(["project"]);

    // Override order, as the agent reads it (db/queries/env.sql ListSealedForApp):
    // the app's row wins, project-only keys stay.
    const merged = await db().execute(sql`
      SELECT DISTINCT ON (key) key, sealed_value FROM env_vars
      WHERE project_id = ${project.id} AND (app_id IS NULL OR app_id = ${app.id})
      ORDER BY key, (app_id IS NULL), id`);
    const byKey = Object.fromEntries(
      (merged as unknown as Array<{ key: string; sealed_value: Buffer }>).map((r) => [
        r.key,
        open(r.sealed_value),
      ]),
    );
    expect(byKey).toEqual({ A: "app-3", ONLY_P: "p" });
  });

  it("refuses reserved and malformed names, oversized input and duplicates, without echoing values", async () => {
    const dev = await makeUser();
    const project = await makeProject([[dev, "developer"]]);
    const app = await makeApp(project.id);
    const base = `/api/projects/${project.slug}/apps/${app.slug}/env`;
    const secret = `leak-${tag()}-${tag()}`;
    const logged: string[] = [];
    for (const m of ["log", "error", "warn", "info", "debug"] as const) {
      vi.spyOn(console, m).mockImplementation((...a: unknown[]) => {
        logged.push(a.map(String).join(" "));
      });
    }

    for (const key of [
      "PORT",
      "HOSTNAME",
      "MODULO_TOKEN",
      "MODULO_TOKEN",
      "1BAD",
      "has space",
      "x".repeat(129),
    ]) {
      const res = await request(dev, "PUT", base, { vars: [{ key, value: secret }] });
      expect(res.status, key).toBe(400);
      expect(JSON.stringify(res.json)).not.toContain(secret);
    }
    const reserved = await request(dev, "PUT", base, { vars: [{ key: "PORT", value: secret }] });
    expect(JSON.stringify(reserved.json)).toContain("reserved");

    const dup = await request(dev, "PUT", base, {
      vars: [
        { key: "A", value: secret },
        { key: "A", value: secret },
      ],
    });
    expect(dup.status).toBe(400);
    const empty = await request(dev, "PUT", base, { vars: [] });
    expect(empty.status).toBe(400);
    const many = await request(dev, "PUT", base, {
      vars: Array.from({ length: 101 }, (_, i) => ({ key: `K${i}`, value: secret })),
    });
    expect(many.status).toBe(400);
    const big = await request(dev, "PUT", base, {
      vars: [{ key: "BIG", value: secret + "y".repeat(32 * 1024) }],
    });
    expect(big.status).toBe(400);
    const huge = await request(dev, "PUT", base, {
      vars: [{ key: "HUGE", value: secret + "y".repeat(300 * 1024) }],
    });
    expect(huge.status).toBe(413);
    expect((await request(dev, "PUT", base, { vars: "nope", extra: secret })).status).toBe(400);

    expect(logged.join("\n")).not.toContain(secret);
    const rows = await db().select().from(envVars).where(eq(envVars.projectId, project.id));
    expect(rows).toHaveLength(0);
  });

  it("deletes, audits key names only, and reports who needs a redeploy", async () => {
    const dev = await makeUser();
    const project = await makeProject([[dev, "developer"]]);
    const live = await makeApp(project.id);
    const overriding = await makeApp(project.id);
    const idle = await makeApp(project.id); // never deployed
    await markLive(live.id);
    await markLive(overriding.id);
    const secret = `audit-${tag()}-${tag()}`;

    await request(dev, "PUT", `/api/projects/${project.slug}/apps/${overriding.slug}/env`, {
      vars: [{ key: "SHARED", value: "mine" }],
    });
    const projectPut = await request(dev, "PUT", `/api/projects/${project.slug}/env`, {
      vars: [{ key: "SHARED", value: secret }],
    });
    expect(projectPut.json.affectedApps).toEqual([live.slug]);
    expect(projectPut.json.affectedApps).not.toContain(idle.slug);

    const appPut = await request(
      dev,
      "PUT",
      `/api/projects/${project.slug}/apps/${live.slug}/env`,
      {
        vars: [{ key: "TOKEN", value: secret }],
      },
    );
    expect(appPut.json.needsRedeploy).toBe(true);
    const idlePut = await request(
      dev,
      "PUT",
      `/api/projects/${project.slug}/apps/${idle.slug}/env`,
      {
        vars: [{ key: "TOKEN", value: secret }],
      },
    );
    expect(idlePut.json.needsRedeploy).toBe(false);

    const del = await request(
      dev,
      "DELETE",
      `/api/projects/${project.slug}/apps/${live.slug}/env/TOKEN`,
    );
    expect(del.status).toBe(200);
    expect(
      (await request(dev, "DELETE", `/api/projects/${project.slug}/apps/${live.slug}/env/TOKEN`))
        .status,
    ).toBe(404);
    expect((await request(dev, "DELETE", `/api/projects/${project.slug}/env/SHARED`)).status).toBe(
      200,
    );

    const log = await db().select().from(auditLog).where(eq(auditLog.projectId, project.id));
    const actions = log.map((l) => l.action);
    expect(actions).toContain("env.set");
    expect(actions).toContain("env.delete");
    const blob = JSON.stringify(log);
    expect(blob).not.toContain(secret);
    expect(blob).toContain("TOKEN");
  });

  it("a database link and a variable can't share a name, in either direction", async () => {
    const dev = await makeUser();
    const project = await makeProject([[dev, "developer"]]);
    const app = await makeApp(project.id);
    const [dbRow] = await db()
      .insert(databases)
      .values({
        projectId: project.id,
        slug: "main",
        kind: "postgres",
        version: "18",
        memoryMb: 256,
        cpuMillis: 500,
        diskQuotaMb: 512,
        createdVia: "panel",
      })
      .returning({ id: databases.id });
    if (dbRow) madeDbs.push(dbRow.id);
    const link = {
      databaseId: dbRow?.id as string,
      appId: app.id,
      projectId: project.id,
      envKey: "DATABASE_URL",
    };
    const aBase = `/api/projects/${project.slug}/apps/${app.slug}/env`;
    const pBase = `/api/projects/${project.slug}/env`;

    // Variable first, then the link: the trigger refuses the link.
    await request(dev, "PUT", aBase, { vars: [{ key: "DATABASE_URL", value: "x" }] });
    await expect(db().insert(databaseLinks).values(link)).rejects.toThrow();
    await request(dev, "DELETE", `${aBase}/DATABASE_URL`);

    // Link first, then the variable, at app and at project level.
    await db().insert(databaseLinks).values(link);
    for (const base of [aBase, pBase]) {
      const res = await request(dev, "PUT", base, {
        vars: [{ key: "DATABASE_URL", value: "plain-secret-value" }],
      });
      expect(res.status).toBe(409);
      expect(res.json.error).toBe("set_by_database");
      expect(res.json.message).toBe("DATABASE_URL is set by a linked database");
      expect(JSON.stringify(res.json)).not.toContain("plain-secret-value");
    }
    // Other names still work.
    expect(
      (await request(dev, "PUT", aBase, { vars: [{ key: "OTHER", value: "y" }] })).status,
    ).toBe(200);

    // The list shows the link read-only, with no value of any kind.
    const list = await request(dev, "GET", aBase);
    expect(list.json.links).toEqual([
      {
        key: "DATABASE_URL",
        scope: "database",
        readOnly: true,
        database: "main",
        kind: "postgres",
        label: "Set by database main",
      },
    ]);
    expect((list.json as { vars: { key: string }[] }).vars.map((v) => v.key)).toEqual(["OTHER"]);
  });

  it("answers 503 until the agent has published its key", async () => {
    const dev = await makeUser();
    const project = await makeProject([[dev, "developer"]]);
    const app = await makeApp(project.id);
    await db().delete(platformKeys).where(eq(platformKeys.name, AGENT_KEY_NAME));
    resetKeyCache();
    const res = await request(dev, "PUT", `/api/projects/${project.slug}/apps/${app.slug}/env`, {
      vars: [{ key: "A", value: "x" }],
    });
    expect(res.status).toBe(503);
    expect(res.json.error).toBe("agent_key_missing");
    expect(JSON.stringify(res.json)).toContain("agent hasn't published its key");
  });

  describe("total limit per scope (200 variables, 48 KB of plaintext)", () => {
    const names = (from: number, n: number) =>
      Array.from({ length: n }, (_, i) => ({ key: `V_${from + i}`, value: "x" }));
    const put = (u: Awaited<ReturnType<typeof makeUser>>, base: string, vars: unknown[]) =>
      request(u, "PUT", base, { vars });

    it("refuses variable 201 in a scope, but keeps the scopes apart", async () => {
      const dev = await makeUser();
      const project = await makeProject([[dev, "developer"]]);
      const app = await makeApp(project.id);
      const pBase = `/api/projects/${project.slug}/env`;
      const aBase = `/api/projects/${project.slug}/apps/${app.slug}/env`;
      expect((await put(dev, pBase, names(0, 100))).status).toBe(200);
      expect((await put(dev, pBase, names(100, 100))).status).toBe(200);
      const over = await put(dev, pBase, names(200, 1));
      expect(over.status).toBe(409);
      expect(over.json.error).toBe("env_limit");
      // Replacing an existing name is not growth.
      expect((await put(dev, pBase, [{ key: "V_0", value: "changed" }])).status).toBe(200);
      // The app scope has its own 200.
      expect((await put(dev, aBase, names(0, 100))).status).toBe(200);
      expect((await put(dev, aBase, names(100, 100))).status).toBe(200);
      expect((await put(dev, aBase, names(200, 1))).status).toBe(409);
    });

    it("refuses more than 48 KB of plaintext in a scope", async () => {
      const dev = await makeUser();
      const project = await makeProject([[dev, "developer"]]);
      const base = `/api/projects/${project.slug}/env`;
      const big = (k: string, kb: number) => ({ key: k, value: "y".repeat(kb * 1024) });
      expect((await put(dev, base, [big("BIG_0", 32)])).status).toBe(200);
      expect((await put(dev, base, [big("BIG_1", 16)])).status).toBe(200);
      const over = await put(dev, base, [{ key: "ONE_MORE", value: "z" }]);
      expect(over.status).toBe(409);
      expect(over.json.error).toBe("env_limit");
    });

    it("keeps rows from before the 48 KB limit readable and deletable", async () => {
      const dev = await makeUser();
      const project = await makeProject([[dev, "developer"]]);
      const base = `/api/projects/${project.slug}/env`;
      // 100 KB of plaintext, written straight to the table (the old limit was 256 KB).
      await db()
        .insert(envVars)
        .values(
          [0, 1, 2].map((i) => ({
            projectId: project.id,
            key: `OLDBIG_${i}`,
            sealedValue: Buffer.alloc(48 + 33 * 1024),
            keyId: "testkey1",
          })),
        );
      expect((await request(dev, "GET", base)).status).toBe(200);
      expect((await put(dev, base, [{ key: "NEW_ONE", value: "x" }])).status).toBe(409); // growth
      expect((await put(dev, base, [{ key: "OLDBIG_0", value: "x" }])).status).toBe(200); // shrinks
      expect((await request(dev, "DELETE", `${base}/OLDBIG_1`)).status).toBe(200);
    });

    it("lets someone over the cap delete and shrink, but not grow", async () => {
      const dev = await makeUser();
      const project = await makeProject([[dev, "developer"]]);
      const base = `/api/projects/${project.slug}/env`;
      // Rows from before the cap existed: 210 variables, written straight to the table.
      await db()
        .insert(envVars)
        .values(
          Array.from({ length: 210 }, (_, i) => ({
            projectId: project.id,
            key: `OLD_${i}`,
            sealedValue: Buffer.alloc(48 + 10),
            keyId: "testkey1",
          })),
        );
      expect((await put(dev, base, names(0, 1))).status).toBe(409); // a new name
      expect((await put(dev, base, [{ key: "OLD_1", value: "x".repeat(50) }])).status).toBe(409);
      expect((await put(dev, base, [{ key: "OLD_1", value: "x" }])).status).toBe(200); // shrinks
      expect((await request(dev, "DELETE", `${base}/OLD_2`)).status).toBe(200);
    });

    it("holds under parallel requests", async () => {
      const dev = await makeUser();
      const project = await makeProject([[dev, "developer"]]);
      const base = `/api/projects/${project.slug}/env`;
      const results = await Promise.all(
        [0, 1, 2, 3, 4, 5].map((i) => put(dev, base, names(i * 100, 100))),
      );
      expect(results.filter((r) => r.status === 200).length).toBe(2);
      expect(results.filter((r) => r.status === 409).length).toBe(4);
      const rows = await db().select().from(envVars).where(eq(envVars.projectId, project.id));
      expect(rows.length).toBe(200);
    });
  });
});
