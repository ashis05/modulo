import {
  auditLog,
  backups,
  databases,
  db,
  jobs,
  platformKeys,
  projectBackupTargets,
} from "@server/db";
import { resetRateLimits } from "@server/ratelimit";
import { AGENT_KEY_NAME, resetKeyCache } from "@server/seal";
import { generateX25519Identity, identityToRecipient } from "age-encryption";
import { eq, inArray } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

// The backup target API. The credentials are sealed in the browser (here:
// by the test), so the panel stores bytes it cannot open and no route may return them.

const ACCESS = "AKIA-TEST-ACCESS-ID-77";
const SECRET = "very-secret-S3-key-0123456789-ABCDEFG";
const ENDPOINT = "https://abc123.r2.cloudflarestorage.com";

let kp: { publicKey: Uint8Array; privateKey: Uint8Array };
let privateKey: string; // the age private key: must never come back from any route
let recipient: string;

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
  privateKey = await generateX25519Identity();
  recipient = await identityToRecipient(privateKey);
});
beforeEach(async () => {
  resetRateLimits();
  await publishKey();
});

const sealed = (access = ACCESS, secret = SECRET) =>
  Buffer.from(
    sodium.crypto_box_seal(
      JSON.stringify({ access_key_id: access, secret_access_key: secret }),
      kp.publicKey,
    ),
  ).toString("base64");

const body = (over: Record<string, unknown> = {}) => ({
  endpoint: ENDPOINT,
  bucket: "my-backups",
  prefix: "",
  includeRedis: false,
  enabled: true,
  ageRecipient: recipient,
  credentials: { sealed: sealed(), keyId: "testkey1" },
  ...over,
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
  return {
    owner,
    admin,
    dev,
    viewer,
    outsider,
    project,
    url: `/api/projects/${project.slug}/backup-target`,
  };
}

const testOf = (r: { json: Record<string, unknown> }) => r.json.test as Record<string, unknown>;

const row = async (projectId: string) =>
  (
    await db()
      .select()
      .from(projectBackupTargets)
      .where(eq(projectBackupTargets.projectId, projectId))
  )[0];

// Nothing the API returns may contain a credential, a sealed blob or the age private key.
function expectClean(...responses: unknown[]) {
  for (const r of responses) {
    const text = JSON.stringify(r);
    for (const leak of [
      ACCESS,
      SECRET,
      privateKey,
      sealed(),
      "sealed",
      "secret",
      "AGE-SECRET-KEY",
    ]) {
      expect(text, `response leaks ${leak.slice(0, 12)}`).not.toContain(leak);
    }
  }
}

describe("backup target API: permissions", () => {
  it("developer sees a summary; admin manages; viewer and outsiders get nothing", async () => {
    const s = await setup();
    expect((await request(null, "GET", s.url)).status).toBe(401);
    expect((await request(s.outsider, "GET", s.url)).status).toBe(404);
    expect((await request(s.viewer, "GET", s.url)).status).toBe(403);
    expect((await request(s.dev, "GET", s.url)).json).toEqual({ configured: false });

    // Writes: developers are refused (403), outsiders get 404 before any validation.
    expect((await request(s.dev, "PUT", s.url, body())).status).toBe(403);
    expect((await request(s.viewer, "PUT", s.url, body())).status).toBe(403);
    expect((await request(s.outsider, "PUT", s.url, { nonsense: true })).status).toBe(404);
    expect((await request(s.dev, "POST", `${s.url}/test`)).status).toBe(403);
    expect((await request(s.dev, "DELETE", s.url, { confirm: s.project.slug })).status).toBe(403);
    expect((await request(s.outsider, "DELETE", s.url, { confirm: "x" })).status).toBe(404);

    const put = await request(s.admin, "PUT", s.url, body());
    expect(put.status).toBe(200);
    expect((await request(s.owner, "GET", s.url)).status).toBe(200);
  });

  it("a developer does not see where the bucket is, only how backups are doing", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    const dev = await request(s.dev, "GET", s.url);
    expect(dev.status).toBe(200);
    expect(dev.json).toMatchObject({ configured: true, enabled: true, includeRedis: false });
    expect(dev.json.recipientFingerprint).toMatch(/^[0-9a-f]{12}$/);
    for (const k of ["endpoint", "bucket", "prefix", "ageRecipient", "hasCredentials"]) {
      expect(dev.json, k).not.toHaveProperty(k);
    }
    const admin = await request(s.admin, "GET", s.url);
    expect(admin.json).toMatchObject({
      endpoint: ENDPOINT,
      bucket: "my-backups",
      prefix: "modulo/",
      ageRecipient: recipient,
      hasCredentials: true,
    });
    expectClean(dev.json, admin.json);
  });
});

describe("backup target API: saving", () => {
  it("stores the sealed bytes as they came, returns nothing secret and writes a clean audit row", async () => {
    const s = await setup();
    const blob = sealed();
    const r = await request(
      s.admin,
      "PUT",
      s.url,
      body({ credentials: { sealed: blob, keyId: "testkey1" } }),
    );
    expect(r.status).toBe(200);
    expectClean(r.json);

    const t = await row(s.project.id);
    expect(t).toMatchObject({
      endpoint: ENDPOINT,
      bucket: "my-backups",
      prefix: "modulo/",
      region: "auto",
      keyId: "testkey1",
      ageRecipient: recipient,
      configRev: 1,
      testOk: null,
      testedAt: null,
    });
    const stored = Buffer.from(t?.sealedCredentials as Buffer);
    expect(stored.equals(Buffer.from(blob, "base64"))).toBe(true);
    expect(stored.includes(Buffer.from(SECRET))).toBe(false);
    // The agent's key opens it; the panel cannot.
    const opened = sodium.to_string(
      sodium.crypto_box_seal_open(new Uint8Array(stored), kp.publicKey, kp.privateKey),
    );
    expect(JSON.parse(opened)).toEqual({ access_key_id: ACCESS, secret_access_key: SECRET });

    const audit = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    expect(audit.map((a) => a.action)).toEqual(["backup.target_set"]);
    expect(audit[0]?.actorId).toBe(s.admin.id);
    expect(audit[0]?.metadata).toEqual({
      created: true,
      changed: ["endpoint", "bucket", "prefix", "recipient", "credentials"],
    });
    // Field names only: no value of any field is in the audit row.
    const flat = JSON.stringify(audit);
    for (const v of [ENDPOINT, "my-backups", recipient, ACCESS, SECRET, "abc123"]) {
      expect(flat).not.toContain(v);
    }
  });

  it("validates every field, answers with fixed codes and echoes nothing", async () => {
    const s = await setup();
    const cases: Array<[string, Record<string, unknown>, string]> = [
      ["plain http", { endpoint: "http://abc123.r2.cloudflarestorage.com" }, "invalid_endpoint"],
      [
        "userinfo",
        { endpoint: `https://user:${SECRET}@abc123.r2.cloudflarestorage.com` },
        "invalid_endpoint",
      ],
      ["a path", { endpoint: `${ENDPOINT}/bucket` }, "invalid_endpoint"],
      ["a query", { endpoint: `${ENDPOINT}?x=1` }, "invalid_endpoint"],
      ["an IP literal", { endpoint: "https://10.0.0.5" }, "invalid_endpoint"],
      ["an IPv6 literal", { endpoint: "https://[::1]" }, "invalid_endpoint"],
      ["localhost", { endpoint: "https://localhost" }, "invalid_endpoint"],
      ["one label", { endpoint: "https://db" }, "invalid_endpoint"],
      ["internal name", { endpoint: "https://panel.internal" }, "invalid_endpoint"],
      ["space", { endpoint: "https://a b.example.com" }, "invalid_endpoint"],
      ["upper-case bucket", { bucket: "MyBucket" }, "invalid_bucket"],
      ["short bucket", { bucket: "ab" }, "invalid_bucket"],
      ["ip-like bucket", { bucket: "192.168.1.1" }, "invalid_bucket"],
      ["double dot bucket", { bucket: "my..bucket" }, "invalid_bucket"],
      ["prefix with ..", { prefix: "a/../b" }, "invalid_prefix"],
      ["prefix from the root", { prefix: "/abs" }, "invalid_prefix"],
      ["prefix with //", { prefix: "a//b" }, "invalid_prefix"],
      ["prefix with a space", { prefix: "a b" }, "invalid_prefix"],
      ["bad recipient", { ageRecipient: "age1notvalid" }, "invalid_recipient"],
      ["the private key as recipient", { ageRecipient: privateKey }, "invalid_recipient"],
      [
        "a bad checksum",
        { ageRecipient: `${recipient.slice(0, -1)}${recipient.endsWith("q") ? "p" : "q"}` },
        "invalid_recipient",
      ],
      [
        "junk credentials",
        { credentials: { sealed: "not base64!", keyId: "testkey1" } },
        "invalid_credentials",
      ],
      [
        "plaintext as credentials",
        { credentials: { sealed: Buffer.from(SECRET).toString("base64"), keyId: "testkey1" } },
        "invalid_credentials",
      ],
      [
        "credentials sealed to a replaced key",
        { credentials: { sealed: sealed(), keyId: "oldkey" } },
        "key_changed",
      ],
      ["no credentials for a new target", { credentials: undefined }, "credentials_required"],
    ];
    for (const [name, over, code] of cases) {
      resetRateLimits();
      const r = await request(s.admin, "PUT", s.url, body(over));
      expect(r.status, name).toBeGreaterThanOrEqual(400);
      expect(r.json.error, name).toBe(code);
      expectClean(r.json);
      expect(JSON.stringify(r.json), name).not.toContain("user:");
    }
    // zod errors (wrong types) are a plain 400 with no values.
    const bad = await request(s.admin, "PUT", s.url, { endpoint: 5, bucket: SECRET });
    expect(bad.status).toBe(400);
    expect(JSON.stringify(bad.json)).not.toContain(SECRET);
    expect(await row(s.project.id)).toBeUndefined();
  });

  it("normalises the endpoint and the prefix", async () => {
    const s = await setup();
    const r = await request(
      s.admin,
      "PUT",
      s.url,
      body({ endpoint: "HTTPS://Abc123.R2.CloudflareStorage.com/", prefix: "my/backups" }),
    );
    expect(r.status).toBe(200);
    expect(r.json).toMatchObject({
      endpoint: "https://abc123.r2.cloudflarestorage.com",
      prefix: "my/backups/",
    });
  });

  it("changing the endpoint, bucket, prefix, key or credentials clears the test; other changes keep it", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    const passed = async () =>
      db()
        .update(projectBackupTargets)
        .set({ testedAt: new Date(), testOk: true, testErrorCode: null })
        .where(eq(projectBackupTargets.projectId, s.project.id));
    const noCreds = { credentials: undefined };

    await passed();
    let r = await request(
      s.admin,
      "PUT",
      s.url,
      body({ ...noCreds, includeRedis: true, enabled: false }),
    );
    expect(r.status).toBe(200);
    expect(testOf(r)).toMatchObject({ ok: true });
    expect((await row(s.project.id))?.configRev).toBe(1);

    for (const [name, over] of [
      ["bucket", { bucket: "another-bucket" }],
      ["prefix", { prefix: "other/" }],
    ] as const) {
      await passed();
      r = await request(s.admin, "PUT", s.url, body({ ...noCreds, ...over }));
      expect(r.status, name).toBe(200);
      expect(testOf(r), name).toEqual({ ok: null, testedAt: null, errorCode: null });
    }
    expect((await row(s.project.id))?.configRev).toBe(3);

    const fp = r.json.recipientFingerprint;
    await passed();
    const other = await identityToRecipient(await generateX25519Identity());
    r = await request(
      s.admin,
      "PUT",
      s.url,
      body({ ...noCreds, ageRecipient: other, bucket: "another-bucket", prefix: "other/" }),
    );
    expect(testOf(r).ok).toBeNull();
    expect(r.json.recipientFingerprint).not.toBe(fp);

    await passed();
    r = await request(
      s.admin,
      "PUT",
      s.url,
      body({
        ageRecipient: other,
        bucket: "another-bucket",
        prefix: "other/",
        credentials: { sealed: sealed("new", "newer-secret-0123456789"), keyId: "testkey1" },
      }),
    );
    expect(testOf(r).ok).toBeNull();

    // The changes are audited by field name.
    const audit = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    const changed = audit.map((a) => (a.metadata as { changed: string[] }).changed);
    const names = new Set(changed.flat());
    for (const f of ["bucket", "prefix", "recipient", "credentials"])
      expect(names.has(f), f).toBe(true);
    expect(changed).toContainEqual([]); // the includeRedis / enabled save
  });

  it("a new endpoint needs the credentials again; the saved ones are never sent to a new host", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    const before = await row(s.project.id);
    const r = await request(
      s.admin,
      "PUT",
      s.url,
      body({ endpoint: "https://evil.example.com", credentials: undefined }),
    );
    expect(r.status).toBe(400);
    expect(r.json.error).toBe("credentials_required");
    const after = await row(s.project.id);
    expect(after?.endpoint).toBe(ENDPOINT);
    expect(after?.configRev).toBe(before?.configRev);
  });

  it("rate limit: the 21st save in a minute is a 429", async () => {
    const s = await setup();
    for (let i = 0; i < 20; i++) {
      expect((await request(s.admin, "PUT", s.url, { bad: true })).status).toBe(400);
    }
    const r = await request(s.admin, "PUT", s.url, { bad: true });
    expect(r.status).toBe(429);
    expect(r.json.error).toBe("rate_limited");
    // A developer is refused by permission first, and does not use up the admin's budget.
    expect((await request(s.dev, "PUT", s.url, body())).status).toBe(403);
  });

  it("a body larger than 8 KB is refused", async () => {
    const s = await setup();
    const r = await request(s.admin, "PUT", s.url, body({ bucket: "x".repeat(9000) }));
    expect(r.status).toBe(413);
  });
});

describe("backup target API: test connection", () => {
  it("queues one backup_test job with ids only, and not a second while one waits", async () => {
    const s = await setup();
    expect((await request(s.admin, "POST", `${s.url}/test`)).json.error).toBe("no_target");
    await request(s.admin, "PUT", s.url, body());
    const r = await request(s.admin, "POST", `${s.url}/test`);
    expect(r.status).toBe(202);
    expect(r.json).toEqual({ ok: true, queued: true });
    const again = await request(s.admin, "POST", `${s.url}/test`);
    expect(again.json).toEqual({ ok: true, queued: false });

    const js = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    expect(js).toHaveLength(1);
    expect(js[0]).toMatchObject({
      type: "backup_test",
      status: "queued",
      requestedBy: s.admin.id,
      payload: { project_id: s.project.id },
    });
    expect((await request(s.dev, "GET", s.url)).json.testing).toBe(true);
    const audit = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    expect(audit.map((a) => a.action).sort()).toEqual([
      "backup.target_set",
      "backup.test_requested",
    ]);
  });

  it("rate limit: the 7th request in a minute is a 429", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    for (let i = 0; i < 6; i++)
      expect((await request(s.admin, "POST", `${s.url}/test`)).status).toBe(202);
    expect((await request(s.admin, "POST", `${s.url}/test`)).status).toBe(429);
  });

  it("shows the agent's result without any secret", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    await db()
      .update(projectBackupTargets)
      .set({ testedAt: new Date(), testOk: false, testErrorCode: "auth_failed" })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    const r = await request(s.dev, "GET", s.url);
    expect(r.json.test).toMatchObject({ ok: false, errorCode: "auth_failed" });
    expectClean(r.json);
  });
});

describe("backup target API: turning backups off", () => {
  it("needs the project slug typed, keeps history and fails waiting backups", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    await db().insert(backups).values({
      projectId: s.project.id,
      databaseId: crypto.randomUUID(),
      databaseSlug: "main",
      databaseKind: "postgres",
      kind: "manual",
    });
    expect((await request(s.admin, "DELETE", s.url, { confirm: "wrong" })).json.error).toBe(
      "confirmation_mismatch",
    );
    expect(await row(s.project.id)).toBeDefined();

    const r = await request(s.admin, "DELETE", s.url, { confirm: s.project.slug });
    expect(r.status).toBe(200);
    expect(await row(s.project.id)).toBeUndefined();
    const [b] = await db().select().from(backups).where(eq(backups.projectId, s.project.id));
    expect(b).toMatchObject({ status: "failed", errorCode: "not_configured" });
    expect((await request(s.admin, "DELETE", s.url, { confirm: s.project.slug })).status).toBe(404);
    const audit = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    expect(audit.map((a) => a.action)).toContain("backup.target_removed");
  });
});

describe("Back up now", () => {
  // The platform allows only a few databases, so each test removes its own.
  const made: string[] = [];
  afterEach(async () => {
    if (made.length)
      await db()
        .delete(databases)
        .where(inArray(databases.id, made.splice(0)));
  });
  async function ready(
    projectId: string,
    over: Partial<typeof databases.$inferInsert> = {},
  ): Promise<{ id: string; slug: string }> {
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
        sealedAdminPassword: over.kind === "redis" ? secret : null,
        keyId: "k",
        imageRef: "registry/img@sha256:abc",
        ...over,
      })
      .returning({ id: databases.id, slug: databases.slug });
    made.push(d?.id as string);
    return d as { id: string; slug: string };
  }
  const mine = (projectId: string) =>
    db().select().from(backups).where(eq(backups.projectId, projectId));
  const markTested = (projectId: string) =>
    db()
      .update(projectBackupTargets)
      .set({ testOk: true, testedAt: new Date() })
      .where(eq(projectBackupTargets.projectId, projectId));

  it("needs backup.manage: a developer and a viewer are refused, an admin queues a manual backup", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    await markTested(s.project.id);
    const d = await ready(s.project.id);
    const url = `/api/projects/${s.project.slug}/databases/${d.slug}/backups`;
    for (const who of [s.dev, s.viewer]) {
      expect((await request(who, "POST", url)).status).toBe(403);
    }
    expect((await request(s.outsider, "POST", url)).status).toBe(404);
    expect(await mine(s.project.id)).toHaveLength(0);

    const r = await request(s.admin, "POST", url);
    expect(r.status).toBe(202);
    const [b] = await db().select().from(backups).where(eq(backups.projectId, s.project.id));
    expect(r.json).toEqual({ ok: true, backupId: b?.id });
    expect(b).toMatchObject({
      status: "queued",
      kind: "manual",
      databaseId: d.id,
      databaseSlug: d.slug,
      databaseKind: "postgres",
      engineVersion: "18",
      requestedBy: s.admin.id,
    });
    const js = await db().select().from(jobs).where(eq(jobs.projectId, s.project.id));
    expect(js.filter((j) => j.type === "backup_run")).toMatchObject([
      { status: "queued", requestedBy: s.admin.id, payload: { backup_id: b?.id } },
    ]);
    const audit = await db().select().from(auditLog).where(eq(auditLog.projectId, s.project.id));
    const a = audit.find((x) => x.action === "backup.requested");
    expect(a).toMatchObject({ target: d.slug, actorId: s.admin.id });
    expectClean(r.json, a?.metadata);

    // A second one while the first waits: 409.
    const again = await request(s.admin, "POST", url);
    expect(again.status).toBe(409);
    expect(again.json).toMatchObject({ error: "backup_running" });
    expect(await mine(s.project.id)).toHaveLength(1);
  });

  it("refuses with fixed codes: no target, disabled, untested, not ready, redis not included", async () => {
    const s = await setup();
    const d = await ready(s.project.id);
    const url = (slug: string) => `/api/projects/${s.project.slug}/databases/${slug}/backups`;
    expect((await request(s.admin, "POST", url(d.slug))).json.error).toBe("no_target");
    await request(s.admin, "PUT", s.url, body());
    expect((await request(s.admin, "POST", url(d.slug))).json.error).toBe("target_untested");
    await markTested(s.project.id);
    await db()
      .update(projectBackupTargets)
      .set({ enabled: false })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    expect((await request(s.admin, "POST", url(d.slug))).json.error).toBe("target_disabled");
    await db()
      .update(projectBackupTargets)
      .set({ enabled: true })
      .where(eq(projectBackupTargets.projectId, s.project.id));
    const creating = await ready(s.project.id, { status: "creating" });
    expect((await request(s.admin, "POST", url(creating.slug))).json.error).toBe("not_ready");
    const redis = await ready(s.project.id, { kind: "redis", version: "8" });
    expect((await request(s.admin, "POST", url(redis.slug))).json.error).toBe("redis_not_included");
    expect((await request(s.admin, "POST", url("nope"))).status).toBe(404);
    expect(await mine(s.project.id)).toHaveLength(0);
  });

  it("rate limit: the 7th request in an hour is a 429", async () => {
    const s = await setup();
    await request(s.admin, "PUT", s.url, body());
    await markTested(s.project.id);
    const d = await ready(s.project.id);
    const url = `/api/projects/${s.project.slug}/databases/${d.slug}/backups`;
    let last = 0;
    for (let i = 0; i < 7; i++) {
      // Each finished attempt frees the one-open-backup slot.
      await db()
        .update(backups)
        .set({ status: "failed", errorCode: "dump_failed", finishedAt: new Date() })
        .where(eq(backups.projectId, s.project.id));
      last = (await request(s.admin, "POST", url)).status;
    }
    expect(last).toBe(429);
  });
});
