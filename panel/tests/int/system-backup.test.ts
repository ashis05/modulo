import { auditLog, db, jobs, platformKeys, systemBackupSettings, systemBackups } from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import { AGENT_KEY_NAME, resetKeyCache } from "@server/seal";
import { generateX25519Identity, identityToRecipient } from "age-encryption";
import { desc, eq, inArray } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { beforeAll, beforeEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

// The system backup API. Platform admins only. The credentials are
// sealed in the browser (here: by the test), so the panel stores bytes it cannot
// open and no route may return them.

const ACCESS = "AKIA-SYSTEM-ACCESS-ID-55";
const SECRET = "system-secret-S3-key-0123456789-ZYXWV";
const ENDPOINT = "https://sys123.r2.cloudflarestorage.com";
const URL = "/api/admin/system-backup";

let kp: { publicKey: Uint8Array; privateKey: Uint8Array };
let privDb: string;
let privKeys: string;
let recipDb: string;
let recipKeys: string;

beforeAll(async () => {
  await sodium.ready;
  kp = sodium.crypto_box_keypair();
  privDb = await generateX25519Identity();
  privKeys = await generateX25519Identity();
  recipDb = await identityToRecipient(privDb);
  recipKeys = await identityToRecipient(privKeys);
});
beforeEach(async () => {
  resetRateLimits();
  await db().delete(systemBackups);
  await db().delete(systemBackupSettings);
  await db()
    .delete(jobs)
    .where(inArray(jobs.type, ["system_backup_run", "system_backup_test"]));
  await db()
    .insert(platformKeys)
    .values({ name: AGENT_KEY_NAME, keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) })
    .onConflictDoUpdate({
      target: platformKeys.name,
      set: { keyId: "testkey1", publicKey: Buffer.from(kp.publicKey) },
    });
  resetKeyCache();
});

const sealed = () =>
  Buffer.from(
    sodium.crypto_box_seal(
      JSON.stringify({ access_key_id: ACCESS, secret_access_key: SECRET }),
      kp.publicKey,
    ),
  ).toString("base64");

const body = (over: Record<string, unknown> = {}) => ({
  endpoint: ENDPOINT,
  bucket: "system-backups",
  prefix: "",
  enabled: true,
  ageRecipientDb: recipDb,
  ageRecipientKeys: recipKeys,
  credentials: { sealed: sealed(), keyId: "testkey1" },
  ...over,
});

// Nothing the API returns may contain a credential, a sealed blob or an age private key.
function expectClean(...responses: unknown[]) {
  for (const r of responses) {
    const text = JSON.stringify(r);
    for (const leak of [
      ACCESS,
      SECRET,
      privDb,
      privKeys,
      sealed(),
      "sealed",
      "secret",
      "AGE-SECRET-KEY",
    ]) {
      expect(text, `response leaks ${leak.slice(0, 12)}`).not.toContain(leak);
    }
  }
}

async function users() {
  const admin = await makeUser({ admin: true });
  const owner = await makeUser(); // owns a project, but is not a platform admin
  await makeProject([[owner, "owner"]]);
  const plain = await makeUser();
  return { admin, owner, plain };
}

const settingsRow = async () => (await db().select().from(systemBackupSettings))[0];
const audits = async () =>
  (await db().select().from(auditLog).orderBy(desc(auditLog.id))).filter((a) =>
    a.action.startsWith("system_backup."),
  );

describe("system backup API: who may use it", () => {
  it("only a platform admin; a project owner gets 403 on every route, a signed-out caller 401", async () => {
    const { admin, owner, plain } = await users();
    const calls: [string, string, unknown?][] = [
      ["GET", URL],
      ["PUT", URL, body()],
      ["POST", `${URL}/test`],
      ["POST", `${URL}/run`],
    ];
    for (const [m, p, b] of calls) {
      expect((await request(null, m, p, b)).status, `${m} ${p} signed out`).toBe(401);
      expect((await request(owner, m, p, b)).status, `${m} ${p} owner`).toBe(403);
      expect((await request(plain, m, p, b)).status, `${m} ${p} plain user`).toBe(403);
    }
    // Nothing was created by the refused calls.
    expect(await settingsRow()).toBeUndefined();
    expect((await request(admin, "GET", URL)).json).toEqual({ configured: false });
    expect(await audits()).toHaveLength(0);
  });
});

describe("system backup API: saving", () => {
  it("stores the sealed bytes as they came, returns nothing secret and writes a clean audit row", async () => {
    const { admin } = await users();
    const blob = sealed();
    const r = await request(
      admin,
      "PUT",
      URL,
      body({ credentials: { sealed: blob, keyId: "testkey1" } }),
    );
    expect(r.status).toBe(200);
    expectClean(r.json);
    expect(r.json).toMatchObject({
      configured: true,
      enabled: true,
      bucket: "system-backups",
      prefix: "modulo/",
      sameKey: false,
      hasCredentials: true,
      ageRecipientDb: recipDb,
      ageRecipientKeys: recipKeys,
    });
    expect(r.json.fingerprintDb).toMatch(/^[0-9a-f]{12}$/);
    expect(r.json.fingerprintKeys).not.toBe(r.json.fingerprintDb);

    const t = await settingsRow();
    expect(t).toMatchObject({ keyId: "testkey1", configRev: 1, testOk: null, testedAt: null });
    const stored = Buffer.from(t?.sealedCredentials as Buffer);
    expect(stored.equals(Buffer.from(blob, "base64"))).toBe(true);
    expect(stored.includes(Buffer.from(SECRET))).toBe(false);
    // The agent's key opens it; the panel cannot.
    const opened = sodium.to_string(
      sodium.crypto_box_seal_open(new Uint8Array(stored), kp.publicKey, kp.privateKey),
    );
    expect(JSON.parse(opened)).toEqual({ access_key_id: ACCESS, secret_access_key: SECRET });

    const a = await audits();
    expect(a.map((x) => x.action)).toEqual(["system_backup.settings_set"]);
    expect(a[0]?.actorId).toBe(admin.id);
    expect(a[0]?.metadata).toEqual({
      created: true,
      changed: ["endpoint", "bucket", "prefix", "recipient_db", "recipient_keys", "credentials"],
      sameKey: false,
    });
    const flat = JSON.stringify(a);
    for (const v of [ENDPOINT, "system-backups", recipDb, recipKeys, ACCESS, SECRET, "sys123"]) {
      expect(flat).not.toContain(v);
    }
    // A later read is clean too.
    expectClean((await request(admin, "GET", URL)).json);
  });

  it("accepts one key for both objects and says so", async () => {
    const { admin } = await users();
    const r = await request(admin, "PUT", URL, body({ ageRecipientKeys: recipDb }));
    expect(r.status).toBe(200);
    expect(r.json.sameKey).toBe(true);
    expect((await audits())[0]?.metadata).toMatchObject({ sameKey: true });
  });

  it("validates every input", async () => {
    const { admin } = await users();
    const bad: [Record<string, unknown>, string][] = [
      [{ endpoint: "http://sys123.r2.cloudflarestorage.com" }, "invalid_endpoint"],
      [{ endpoint: "https://127.0.0.1" }, "invalid_endpoint"],
      [{ bucket: "UPPER" }, "invalid_bucket"],
      [{ prefix: "../x" }, "invalid_prefix"],
      [{ ageRecipientDb: "age1nope" }, "invalid_recipient"],
      [{ ageRecipientKeys: "AGE-SECRET-KEY-1" }, "invalid_recipient"],
      [{ credentials: { sealed: "AAAA", keyId: "testkey1" } }, "invalid_credentials"],
      [{ credentials: { sealed: sealed(), keyId: "stale" } }, "key_changed"],
      [{ credentials: undefined }, "credentials_required"],
    ];
    for (const [over, code] of bad) {
      const r = await request(admin, "PUT", URL, body(over));
      expect(r.status, code).toBeGreaterThanOrEqual(400);
      expect(r.json.error, JSON.stringify(Object.keys(over))).toBe(code);
    }
    expect((await request(admin, "PUT", URL, { nonsense: true })).json.error).toBe("invalid_input");
    expect(await settingsRow()).toBeUndefined();
  });

  it("a change that could move backups bumps the revision and clears the test; a plain toggle does not", async () => {
    const { admin } = await users();
    await request(admin, "PUT", URL, body());
    await db()
      .update(systemBackupSettings)
      .set({ testOk: true, testedAt: new Date(), testErrorCode: null });
    // Pause: not a move.
    await request(admin, "PUT", URL, body({ enabled: false, credentials: undefined }));
    expect(await settingsRow()).toMatchObject({ configRev: 1, testOk: true, enabled: false });
    // A new keys recipient: a move.
    const other = await identityToRecipient(await generateX25519Identity());
    await request(admin, "PUT", URL, body({ ageRecipientKeys: other, credentials: undefined }));
    expect(await settingsRow()).toMatchObject({ configRev: 2, testOk: null, testedAt: null });
    // The endpoint changing needs the credentials again and keeps the saved ones otherwise.
    const r = await request(
      admin,
      "PUT",
      URL,
      body({ endpoint: "https://other.example.com", credentials: undefined }),
    );
    expect(r.json.error).toBe("credentials_required");
  });

  it("rate limit: the 21st save in a minute is a 429", async () => {
    const { admin, owner } = await users();
    for (let i = 0; i < 20; i++) {
      expect((await request(admin, "PUT", URL, { bad: true })).status).toBe(400);
    }
    const r = await request(admin, "PUT", URL, { bad: true });
    expect(r.status).toBe(429);
    expect(r.json.error).toBe("rate_limited");
    // A non-admin is refused by permission first, and does not use up the admin's budget.
    expect((await request(owner, "PUT", URL, body())).status).toBe(403);
  });

  it("a body larger than 8 KB is refused", async () => {
    const { admin } = await users();
    const r = await request(admin, "PUT", URL, body({ prefix: "a".repeat(9000) }));
    expect(r.status).toBe(413);
  });
});

describe("system backup API: test and run now", () => {
  it("test queues one job for the requester, once at a time, with an audit row", async () => {
    const { admin } = await users();
    expect((await request(admin, "POST", `${URL}/test`)).json.error).toBe("no_target");
    await request(admin, "PUT", URL, body());
    const first = await request(admin, "POST", `${URL}/test`);
    expect(first.status).toBe(202);
    expect(first.json.queued).toBe(true);
    const second = await request(admin, "POST", `${URL}/test`);
    expect(second.json.queued).toBe(false);
    const q = await db().select().from(jobs).where(eq(jobs.type, "system_backup_test"));
    expect(q).toHaveLength(1);
    expect(q[0]).toMatchObject({ requestedBy: admin.id, projectId: null, payload: {} });
    expect((await audits()).map((a) => a.action)).toContain("system_backup.test_requested");
    expect((await request(admin, "GET", URL)).json.testing).toBe(true);
  });

  it("run now needs a passed test, queues one job for the requester, once at a time", async () => {
    const { admin } = await users();
    expect((await request(admin, "POST", `${URL}/run`)).json.error).toBe("no_target");
    await request(admin, "PUT", URL, body());
    expect((await request(admin, "POST", `${URL}/run`)).json.error).toBe("untested");
    await db().update(systemBackupSettings).set({ testOk: true, testedAt: new Date() });
    const first = await request(admin, "POST", `${URL}/run`);
    expect(first.status).toBe(202);
    expect(first.json.queued).toBe(true);
    expect((await request(admin, "POST", `${URL}/run`)).json.queued).toBe(false);
    const q = await db().select().from(jobs).where(eq(jobs.type, "system_backup_run"));
    expect(q).toHaveLength(1);
    expect(q[0]).toMatchObject({ requestedBy: admin.id, projectId: null });
    expect((await audits()).map((a) => a.action)).toContain("system_backup.run_requested");
    expect((await request(admin, "GET", URL)).json.running).toBe(true);
  });

  it("a stale running row (a run the agent lost) does not block run now", async () => {
    const { admin } = await users();
    await request(admin, "PUT", URL, body());
    await db().update(systemBackupSettings).set({ testOk: true, testedAt: new Date() });
    await db()
      .insert(systemBackups)
      .values({
        kind: "db",
        scheduleKind: "daily",
        runId: crypto.randomUUID(),
        createdAt: new Date(Date.now() - 12 * 3600_000),
      });
    expect((await request(admin, "POST", `${URL}/run`)).json.queued).toBe(true);
  });

  it("test and run are rate limited", async () => {
    const { admin } = await users();
    await request(admin, "PUT", URL, body());
    for (let i = 0; i < 6; i++) await request(admin, "POST", `${URL}/test`);
    expect((await request(admin, "POST", `${URL}/test`)).status).toBe(429);
  });
});

describe("system backup API: the list", () => {
  it("lists the newest objects with codes and sizes, and never a hash, credential or key", async () => {
    const { admin } = await users();
    await request(admin, "PUT", URL, body());
    const runId = crypto.randomUUID();
    await db()
      .insert(systemBackups)
      .values([
        {
          kind: "db",
          scheduleKind: "daily",
          status: "done",
          runId,
          objectKey: "modulo/system/db/20261210T223000Z.sql.gz.age",
          sizeBytes: 1234,
          sha256: Buffer.alloc(32, 7),
          recipientFingerprint: "0123456789ab",
          finishedAt: new Date(),
        },
        {
          kind: "keys",
          scheduleKind: "daily",
          status: "failed",
          runId,
          errorCode: "dump_failed",
          finishedAt: new Date(),
        },
      ]);
    const r = await request(admin, "GET", URL);
    const list = r.json.backups as {
      kind: string;
      status: string;
      sizeBytes: number | null;
      errorCode: string | null;
    }[];
    expect(list.map((b) => [b.kind, b.status, b.sizeBytes, b.errorCode]).sort()).toEqual([
      ["db", "done", 1234, null],
      ["keys", "failed", null, "dump_failed"],
    ]);
    expect(JSON.stringify(r.json)).not.toContain(Buffer.alloc(32, 7).toString("hex"));
    expect(JSON.stringify(r.json)).not.toContain(Buffer.alloc(32, 7).toString("base64"));
    expectClean(r.json);
  });
});
