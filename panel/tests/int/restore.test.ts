import {
  auditLog,
  backups,
  databases,
  db,
  jobs,
  platformKeys,
  projectBackupTargets,
  restoreRequests,
} from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import { AGENT_KEY_NAME, resetKeyCache } from "@server/seal";
import { generateX25519Identity, identityToRecipient } from "age-encryption";
import { and, eq, inArray } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request, type TestUser } from "./helpers";

// The backups list and the restore request. The private key is sealed in
// the browser (here: by the test); the panel stores bytes it cannot open and no route,
// audit row or job payload may carry the key, sealed or not.

let kp: { publicKey: Uint8Array; privateKey: Uint8Array };
let privateKey: string;
let recipient: string;

beforeAll(async () => {
  await sodium.ready;
  kp = sodium.crypto_box_keypair();
  privateKey = await generateX25519Identity();
  recipient = await identityToRecipient(privateKey);
});
beforeEach(async () => {
  resetRateLimits();
  await db()
    .insert(platformKeys)
    .values({ name: AGENT_KEY_NAME, keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) })
    .onConflictDoUpdate({
      target: platformKeys.name,
      set: { keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) },
    });
  resetKeyCache();
});

const sealedKey = (key = privateKey) =>
  Buffer.from(sodium.crypto_box_seal(JSON.stringify({ private_key: key }), kp.publicKey)).toString(
    "base64",
  );

const restoreBody = (backupId: string, over: Record<string, unknown> = {}) => ({
  backupId,
  target: "scratch",
  confirm: "restore",
  key: { sealed: sealedKey(), keyId: "testkey1" },
  ...over,
});

const made: string[] = [];
afterEach(async () => {
  if (made.length)
    await db()
      .delete(databases)
      .where(inArray(databases.id, made.splice(0)));
});

async function setup() {
  const owner = await makeUser();
  const admin = await makeUser();
  const dev = await makeUser();
  const viewer = await makeUser();
  const outsider = await makeUser();
  const project = await makeProject([
    [owner, "owner"],
    [admin, "admin"],
    [dev, "developer"],
    [viewer, "viewer"],
  ]);
  await db()
    .insert(projectBackupTargets)
    .values({
      projectId: project.id,
      endpoint: "https://abc123.r2.cloudflarestorage.com",
      bucket: "my-backups",
      prefix: "modulo/",
      sealedCredentials: Buffer.alloc(80, 1),
      keyId: "testkey1",
      ageRecipient: recipient,
      recipientFingerprint: "aaaaaaaaaaaa",
      testOk: true,
      testedAt: new Date(),
    });
  return { owner, admin, dev, viewer, outsider, project };
}

async function database(projectId: string, over: Partial<typeof databases.$inferInsert> = {}) {
  const secret = Buffer.from("SEALED-SECRET-BYTES");
  const [d] = await db()
    .insert(databases)
    .values({
      projectId,
      slug: `d${crypto.randomUUID().slice(0, 6)}`,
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
      imageRef: "registry/img@sha256:abc",
      ...over,
    })
    .returning({ id: databases.id, slug: databases.slug });
  made.push(d?.id as string);
  return d as { id: string; slug: string };
}

const LEAKS = () => [
  "object_key",
  "objectKey",
  "modulo/main/",
  "sha256",
  "requestedBy",
  "sealed",
  "AGE-SECRET-KEY",
  privateKey,
];

function expectClean(...rs: unknown[]) {
  for (const r of rs) {
    const text = JSON.stringify(r);
    for (const leak of LEAKS()) expect(text, `leaks ${leak.slice(0, 12)}`).not.toContain(leak);
  }
}

let n = 0;
async function backup(
  projectId: string,
  d: { id: string; slug: string },
  over: Partial<typeof backups.$inferInsert> = {},
) {
  n++;
  const [b] = await db()
    .insert(backups)
    .values({
      projectId,
      databaseId: d.id,
      databaseSlug: d.slug,
      databaseKind: "postgres",
      engineVersion: "18",
      kind: "daily",
      status: "done",
      objectKey: `modulo/main/${d.slug}/daily/${n}.sql.gz.age`,
      sizeBytes: 1000 + n,
      sha256: Buffer.alloc(32, n),
      recipientFingerprint: "aaaaaaaaaaaa",
      createdAt: new Date(Date.UTC(2026, 11, 1, 0, n)),
      finishedAt: new Date(Date.UTC(2026, 11, 1, 0, n, 30)),
      ...over,
    })
    .returning({ id: backups.id });
  return b as { id: string };
}

describe("the backups list", () => {
  it("a developer sees it, a viewer does not, an outsider gets 404; no object key or hash ever", async () => {
    const s = await setup();
    const d = await database(s.project.id);
    await backup(s.project.id, d);
    const url = `/api/projects/${s.project.slug}/databases/${d.slug}/backups`;
    expect((await request(null, "GET", url)).status).toBe(401);
    expect((await request(s.outsider, "GET", url)).status).toBe(404);
    expect((await request(s.viewer, "GET", url)).status).toBe(403);
    const dev = await request(s.dev, "GET", url);
    expect(dev.status).toBe(200);
    expectClean(dev.json);
    expect(dev.json.actions).toEqual({ backupNow: false, restore: false });
    const admin = await request(s.admin, "GET", url);
    expect(admin.json.actions).toEqual({ backupNow: true, restore: true });
    expectClean(admin.json);
    // another project's database is 404 for this project's members
    const other = await setup();
    const od = await database(other.project.id);
    expect(
      (
        await request(
          s.admin,
          "GET",
          `/api/projects/${s.project.slug}/databases/${od.slug}/backups`,
        )
      ).status,
    ).toBe(404);
  });

  it("newest first, with a fixed code for a failure, the fingerprint and an older-key flag", async () => {
    const s = await setup();
    const d = await database(s.project.id);
    const b1 = await backup(s.project.id, d);
    const b2 = await backup(s.project.id, d, {
      status: "failed",
      errorCode: "empty",
      objectKey: null,
      sizeBytes: null,
      sha256: null,
    });
    const b3 = await backup(s.project.id, d, { recipientFingerprint: "bbbbbbbbbbbb" });
    const r = await request(
      s.dev,
      "GET",
      `/api/projects/${s.project.slug}/databases/${d.slug}/backups`,
    );
    const list = r.json.backups as Array<Record<string, unknown>>;
    expect(list.map((b) => b.id)).toEqual([b3.id, b2.id, b1.id]);
    expect(list[1]).toMatchObject({ status: "failed", errorCode: "empty", restorable: false });
    expect(list[0]).toMatchObject({ recipientFingerprint: "bbbbbbbbbbbb", otherKey: true });
    expect(list[2]).toMatchObject({ recipientFingerprint: "aaaaaaaaaaaa", otherKey: false });
    // a developer may not restore, so no row offers it
    expect(list.every((b) => b.restorable === false)).toBe(true);
    const admin = await request(
      s.admin,
      "GET",
      `/api/projects/${s.project.slug}/databases/${d.slug}/backups`,
    );
    expect((admin.json.backups as Array<{ restorable: boolean }>).map((b) => b.restorable)).toEqual(
      [true, false, true],
    );
    expect(typeof r.json.nextBackupAt).toBe("string");
  });

  it("'Back up now' is offered only when the API would accept it", async () => {
    const s = await setup();
    const d = await database(s.project.id);
    const url = `/api/projects/${s.project.slug}/databases/${d.slug}/backups`;
    const get = async () => (await request(s.admin, "GET", url)).json;
    expect((await get()).actions).toEqual({ backupNow: true, restore: true });

    const running = await backup(s.project.id, d, { status: "running" });
    expect(await get()).toMatchObject({
      actions: { backupNow: false },
      backupNowBlocked: "backup_running",
    });
    await db().delete(backups).where(eq(backups.id, running.id));

    await db()
      .update(projectBackupTargets)
      .set({ testOk: null, testedAt: null })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    expect(await get()).toMatchObject({
      actions: { backupNow: false },
      backupNowBlocked: "target_untested",
    });
    await db().delete(projectBackupTargets).where(eq(projectBackupTargets.projectId, s.project.id));
    expect(await get()).toMatchObject({ configured: false, actions: { backupNow: false } });
  });

  it("the project list marks backups whose database is gone", async () => {
    const s = await setup();
    const d = await database(s.project.id);
    await backup(s.project.id, d);
    await backup(s.project.id, { id: crypto.randomUUID(), slug: "gone" });
    const r = await request(s.dev, "GET", `/api/projects/${s.project.slug}/backups`);
    expect(r.status).toBe(200);
    const list = r.json.backups as Array<{ databaseSlug: string; databaseExists: boolean }>;
    expect(list.find((b) => b.databaseSlug === "gone")?.databaseExists).toBe(false);
    expect(list.find((b) => b.databaseSlug === d.slug)?.databaseExists).toBe(true);
    expectClean(r.json);
    expect((await request(s.viewer, "GET", `/api/projects/${s.project.slug}/backups`)).status).toBe(
      403,
    );
  });
});

describe("restore", () => {
  const url = (s: { project: { slug: string } }) =>
    `/api/projects/${s.project.slug}/backups/restore`;

  async function ok() {
    const s = await setup();
    const d = await database(s.project.id);
    const b = await backup(s.project.id, d);
    return { s, d, b };
  }

  it("a developer and a viewer get 403, an outsider 404, an admin 202 with the sealed key stored as sent", async () => {
    const { s, b } = await ok();
    const body = restoreBody(b.id);
    for (const who of [s.dev, s.viewer]) {
      expect((await request(who, "POST", url(s), body)).status).toBe(403);
    }
    expect((await request(s.outsider, "POST", url(s), body)).status).toBe(404);
    expect((await request(null, "POST", url(s), body)).status).toBe(401);
    expect(
      await db().select().from(restoreRequests).where(eq(restoreRequests.projectId, s.project.id)),
    ).toHaveLength(0);

    const r = await request(s.admin, "POST", url(s), body);
    expect(r.status).toBe(202);
    expectClean(r.json);
    const [row] = await db()
      .select()
      .from(restoreRequests)
      .where(eq(restoreRequests.projectId, s.project.id));
    expect(r.json).toEqual({ ok: true, restoreId: row?.id });
    expect(row).toMatchObject({
      backupId: b.id,
      target: "scratch",
      userId: s.admin.id,
      status: "queued",
      keyId: "testkey1",
    });
    const stored = Buffer.from(row?.sealedInput as Buffer);
    expect(stored.equals(Buffer.from(body.key.sealed, "base64"))).toBe(true);
    expect(stored.includes(Buffer.from(privateKey))).toBe(false);
    // the agent's key opens it; the panel cannot
    const opened = sodium.to_string(
      sodium.crypto_box_seal_open(new Uint8Array(stored), kp.publicKey, kp.privateKey),
    );
    expect(JSON.parse(opened)).toEqual({ private_key: privateKey });

    // the job carries the request id only, the audit row ids only
    const [job] = await db()
      .select()
      .from(jobs)
      .where(and(eq(jobs.projectId, s.project.id), eq(jobs.type, "backup_restore")));
    expect(job?.payload).toEqual({ restore_id: row?.id });
    expect(job?.requestedBy).toBe(s.admin.id);
    const audit = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    expect(audit.map((a) => a.action)).toEqual(["backup.restore_requested"]);
    const flat = JSON.stringify([job, audit]);
    for (const leak of [privateKey, body.key.sealed, "AGE-SECRET-KEY"]) {
      expect(flat).not.toContain(leak);
    }
  });

  it("refuses 'same' with a fixed code, a wrong confirmation, a bad key blob and a stale agent key", async () => {
    const { s, b } = await ok();
    const cases: Array<[string, Record<string, unknown>, number, string]> = [
      ["same", { target: "same", confirm: "restore" }, 400, "same_not_available"],
      ["same typed with the slug", { target: "same", confirm: "main" }, 400, "same_not_available"],
      ["wrong word", { confirm: "RESTORE" }, 400, "confirmation_mismatch"],
      ["empty word", { confirm: "" }, 400, "confirmation_mismatch"],
      ["junk blob", { key: { sealed: "AAAA", keyId: "testkey1" } }, 400, "invalid_key"],
      ["not base64", { key: { sealed: "!!!!", keyId: "testkey1" } }, 400, "invalid_key"],
      ["old agent key", { key: { sealed: sealedKey(), keyId: "oldkey" } }, 409, "key_changed"],
    ];
    for (const [name, over, status, code] of cases) {
      resetRateLimits();
      const r = await request(s.admin, "POST", url(s), restoreBody(b.id, over));
      expect(r.status, name).toBe(status);
      expect(r.json.error, name).toBe(code);
      expectClean(r.json);
    }
    resetRateLimits();
    expect(
      (await request(s.admin, "POST", url(s), { backupId: b.id, target: "scratch" })).status,
    ).toBe(400);
    expect(
      await db().select().from(restoreRequests).where(eq(restoreRequests.projectId, s.project.id)),
    ).toHaveLength(0);
  });

  it("a backup of another project is 404; a Redis, failed or removed backup is refused", async () => {
    const { s, d, b } = await ok();
    const other = await setup();
    const od = await database(other.project.id);
    const ob = await backup(other.project.id, od);
    expect((await request(s.admin, "POST", url(s), restoreBody(ob.id))).status).toBe(404);
    expect((await request(s.admin, "POST", url(s), restoreBody(crypto.randomUUID()))).status).toBe(
      404,
    );

    const redis = await backup(s.project.id, d, { databaseKind: "redis" });
    let r = await request(s.admin, "POST", url(s), restoreBody(redis.id));
    expect([r.status, r.json.error]).toEqual([409, "redis_not_supported"]);
    for (const status of ["failed", "pruned", "queued"] as const) {
      resetRateLimits();
      const x = await backup(s.project.id, d, {
        status,
        objectKey: null,
        sizeBytes: null,
        sha256: null,
      });
      r = await request(s.admin, "POST", url(s), restoreBody(x.id));
      expect([status, r.status, r.json.error]).toEqual([status, 409, "not_restorable"]);
    }
    resetRateLimits();
    expect((await request(s.admin, "POST", url(s), restoreBody(b.id))).status).toBe(202);
  });

  it("one at a time, and not when the project has no room for another database", async () => {
    const { s, d, b } = await ok();
    expect((await request(s.admin, "POST", url(s), restoreBody(b.id))).status).toBe(202);
    const r = await request(s.admin, "POST", url(s), restoreBody(b.id));
    expect([r.status, r.json.error]).toEqual([409, "restore_running"]);

    await db()
      .update(restoreRequests)
      .set({ status: "failed", sealedInput: null, errorCode: "corrupt" });
    for (let i = 0; i < 3; i++) await database(s.project.id);
    const full = await request(s.admin, "POST", url(s), restoreBody(b.id));
    expect([full.status, full.json.error]).toEqual([409, "database_limit"]);
    expect(d.slug).toBeTruthy();
  });

  it("disaster case: the source database is in error (no volume), its backups still list and restore into a new database", async () => {
    const { s, d, b } = await ok();
    await db()
      .update(databases)
      .set({ status: "error", error: "data volume is missing" })
      .where(eq(databases.id, d.id));
    const list = await request(
      s.dev,
      "GET",
      `/api/projects/${s.project.slug}/databases/${d.slug}/backups`,
    );
    expect(list.status).toBe(200);
    expect((list.json.backups as unknown[]).length).toBe(1);
    expect(list.json.backupNowBlocked).toBeNull(); // a developer cannot back up anyway
    const admin = await request(
      s.admin,
      "GET",
      `/api/projects/${s.project.slug}/databases/${d.slug}/backups`,
    );
    expect(admin.json).toMatchObject({ backupNowBlocked: "not_ready", actions: { restore: true } });
    expect((await request(s.admin, "POST", url(s), restoreBody(b.id))).status).toBe(202);
  });

  it("no target at all is no_target", async () => {
    const { s, b } = await ok();
    await db().delete(projectBackupTargets).where(eq(projectBackupTargets.projectId, s.project.id));
    const r = await request(s.admin, "POST", url(s), restoreBody(b.id));
    expect([r.status, r.json.error]).toEqual([409, "no_target"]);
  });

  it("the rate limit holds: the 4th request in an hour is a 429", async () => {
    const { s, b } = await ok();
    const codes: number[] = [];
    resetRateLimits();
    for (let i = 0; i < 4; i++) {
      const r = await request(s.admin, "POST", url(s), restoreBody(b.id));
      codes.push(r.status);
      // let the next one through the "one at a time" check: it is the limit under test
      await db()
        .update(restoreRequests)
        .set({ status: "failed", sealedInput: null, errorCode: "corrupt" });
    }
    expect(codes).toEqual([202, 202, 202, 429]);
  });
});

describe("restore progress", () => {
  it("shows queued, verifying, applying, done and failed; only to this project; never the key", async () => {
    const s = await setup();
    const d = await database(s.project.id);
    const b = await backup(s.project.id, d);
    const r = await request(
      s.admin,
      "POST",
      `/api/projects/${s.project.slug}/backups/restore`,
      restoreBody(b.id),
    );
    const id = r.json.restoreId as string;
    const get = (who: TestUser | null, slug = s.project.slug) =>
      request(who, "GET", `/api/projects/${slug}/restores/${id}`);
    const set = (v: Partial<typeof restoreRequests.$inferInsert>) =>
      db().update(restoreRequests).set(v).where(eq(restoreRequests.id, id));

    let g = await get(s.dev);
    expect(g.json).toMatchObject({
      phase: "queued",
      status: "queued",
      database: null,
      errorCode: null,
    });
    await set({ status: "running", sealedInput: null });
    expect((await get(s.dev)).json.phase).toBe("verifying");
    const scratch = await database(s.project.id, {
      slug: "main-restore-aaaaaaaa",
      status: "creating",
    });
    // Attempt 1: the agent is making the scratch database, then filling it.
    await set({ attempt: 1 });
    g = await get(s.dev);
    expect(g.json).toMatchObject({ phase: "preparing", attempt: 1, maxAttempts: 3 });
    await set({ targetDatabaseId: scratch.id });
    g = await get(s.dev);
    expect(g.json.phase).toBe("applying");
    expect(g.json.database).toEqual({ slug: "main-restore-aaaaaaaa", status: "creating" });
    // The attempt failed: its empty database is removed and attempt 2 starts fresh.
    await set({ targetDatabaseId: null, scratchRemoved: true });
    await set({ attempt: 2, scratchRemoved: false });
    g = await get(s.dev);
    expect(g.json).toMatchObject({ phase: "preparing", attempt: 2, database: null });
    await set({ status: "done", finishedAt: new Date() });
    expect((await get(s.dev)).json).toMatchObject({ phase: "done", status: "done" });
    // Out of attempts: failed, with the empty database already removed.
    await set({ status: "failed", errorCode: "restore_failed", attempt: 3, scratchRemoved: true });
    g = await get(s.dev);
    expect(g.json).toMatchObject({
      phase: "failed",
      errorCode: "restore_failed",
      attempt: 3,
      maxAttempts: 3,
      scratchRemoved: true,
      database: null,
    });
    expectClean(g.json);

    expect((await get(s.viewer)).status).toBe(403);
    expect((await get(s.outsider)).status).toBe(404);
    const other = await setup();
    expect((await get(other.admin, other.project.slug)).status).toBe(404);
    expect(
      (await request(s.dev, "GET", `/api/projects/${s.project.slug}/restores/not-a-uuid`)).status,
    ).toBe(400);
  });
});
