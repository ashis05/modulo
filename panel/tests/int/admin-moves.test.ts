import { cfAccounts, databases, db, jobs } from "@server/db";
import { and, eq, inArray, sql } from "drizzle-orm";
import { afterEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request, tag } from "./helpers";

// The three admin-only jobs that move existing state to other names.

const projectIds: string[] = [];
afterEach(async () => {
  if (projectIds.length) {
    await db().delete(databases).where(inArray(databases.projectId, projectIds));
    await db().delete(cfAccounts).where(inArray(cfAccounts.projectId, projectIds));
  }
  await db()
    .delete(jobs)
    .where(inArray(jobs.type, ["backup_prefix_move"]));
  projectIds.length = 0;
});

async function setup() {
  const platformAdmin = await makeUser({ admin: true });
  const owner = await makeUser();
  const project = await makeProject([[owner, "owner"]]);
  projectIds.push(project.id);
  return { platformAdmin, owner, project };
}

const jobsOf = (type: string) => db().select().from(jobs).where(eq(jobs.type, type));

describe("admin moves: database_rename", () => {
  it("only a platform admin queues it, once at a time, and only for a finished database", async () => {
    const s = await setup();
    const secret = Buffer.from("SEALED");
    const [row] = await db()
      .insert(databases)
      .values({
        projectId: s.project.id,
        slug: `db-${tag()}`,
        kind: "postgres",
        version: "18",
        memoryMb: 64,
        cpuMillis: 100,
        diskQuotaMb: 128,
        status: "ready",
        sealedPassword: secret,
        sealedRoPassword: secret,
        sealedRwPassword: secret,
        keyId: "k",
        imageRef: "r@sha256:1",
      })
      .returning({ id: databases.id });
    const id = row?.id as string;
    const url = `/api/admin/databases/${id}/rename`;
    expect((await request(s.owner, "POST", url)).status).toBe(403); // a project owner is not enough
    expect((await request(null, "POST", url)).status).toBe(401);
    const q = () =>
      db()
        .select()
        .from(jobs)
        .where(and(eq(jobs.type, "database_rename"), sql`${jobs.payload}->>'database_id' = ${id}`));
    expect(await q()).toHaveLength(0);

    const ok = await request(s.platformAdmin, "POST", url);
    expect(ok.status).toBe(202);
    expect(await q()).toHaveLength(1);
    expect((await q())[0]?.projectId).toBe(s.project.id);
    expect((await request(s.platformAdmin, "POST", url)).status).toBe(409);

    await db().update(databases).set({ status: "creating" }).where(eq(databases.id, id));
    await db().delete(jobs).where(eq(jobs.type, "database_rename"));
    expect((await request(s.platformAdmin, "POST", url)).status).toBe(409);
    expect(
      (await request(s.platformAdmin, "POST", `/api/admin/databases/${crypto.randomUUID()}/rename`))
        .status,
    ).toBe(404);
  });
});

describe("admin moves: backup_prefix_move", () => {
  const url = "/api/admin/backups/prefix-move";

  it("queues the system move for a platform admin only, one at a time", async () => {
    const s = await setup();
    expect(
      (await request(s.owner, "POST", url, { scope: "system", toPrefix: "modulo/" })).status,
    ).toBe(403);
    expect(await jobsOf("backup_prefix_move")).toHaveLength(0);
    for (const bad of ["../x", "a b", "", "a//b"]) {
      expect(
        (await request(s.platformAdmin, "POST", url, { scope: "system", toPrefix: bad })).status,
      ).toBe(400);
    }
    const r = await request(s.platformAdmin, "POST", url, { scope: "system", toPrefix: "modulo" });
    expect(r.status).toBe(202);
    const [j] = await jobsOf("backup_prefix_move");
    expect(j?.payload).toEqual({ scope: "system", to_prefix: "modulo/" });
    expect(j?.projectId).toBeNull();
    expect(
      (await request(s.platformAdmin, "POST", url, { scope: "system", toPrefix: "other/" })).status,
    ).toBe(409);
  });

  it("a project move needs a project and a saved target", async () => {
    const s = await setup();
    const body = { scope: "project", toPrefix: "modulo/" };
    expect((await request(s.platformAdmin, "POST", url, body)).status).toBe(400);
    expect(
      (await request(s.platformAdmin, "POST", url, { ...body, projectId: s.project.id })).status,
    ).toBe(404);
  });
});

describe("admin moves: cf_tunnel_rename", () => {
  it("queues for a connected account only", async () => {
    const s = await setup();
    const [a] = await db()
      .insert(cfAccounts)
      .values({
        projectId: s.project.id,
        name: `cf-${tag()}`,
        accountId: "0123456789abcdef0123456789abcdef",
        sealedApiToken: Buffer.from("x"),
        keyId: "k",
        status: "connecting",
      })
      .returning({ id: cfAccounts.id });
    const id = a?.id as string;
    const url = `/api/admin/cloudflare-accounts/${id}/rename-tunnel`;
    expect((await request(s.owner, "POST", url)).status).toBe(403);
    expect((await request(s.platformAdmin, "POST", url)).status).toBe(409);
    await db().update(cfAccounts).set({ status: "connected" }).where(eq(cfAccounts.id, id));
    expect((await request(s.platformAdmin, "POST", url)).status).toBe(202);
    expect((await request(s.platformAdmin, "POST", url)).status).toBe(409);
    await db().delete(jobs).where(eq(jobs.type, "cf_tunnel_rename"));
  });
});
