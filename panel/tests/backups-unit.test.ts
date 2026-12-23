import { isAgeRecipient, recipientFingerprint } from "@server/agerecipient";
import { ACTIONS, allowed, MIN_ROLE, ROLES } from "@server/permissions";
import { GROUPS } from "@server/ratelimit";
import {
  normaliseEndpoint,
  normalisePrefix,
  sealedBytes,
  targetInput,
  validBucket,
} from "@server/routes/backups";
import { generateAgeKey, keyFileText, lastChars } from "@web/lib/agekey";
import { testErrorText } from "@web/lib/backups";
import { Decrypter, Encrypter } from "age-encryption";
import { describe, expect, it } from "vitest";

describe("the backup permission actions", () => {
  it("backup.view is developer; manage, restore and dump are admin", () => {
    expect(MIN_ROLE["backup.view"]).toBe("developer");
    expect(MIN_ROLE["backup.manage"]).toBe("admin");
    expect(MIN_ROLE["backup.restore"]).toBe("admin");
    expect(MIN_ROLE["database.dump"]).toBe("admin");
    for (const a of ["backup.view", "backup.manage", "backup.restore", "database.dump"] as const) {
      expect(ACTIONS).toContain(a);
      expect(allowed(null, false, a)).toBe(false);
      expect(allowed(null, true, a)).toBe(true);
    }
    expect(allowed("viewer", false, "backup.view")).toBe(false);
    expect(allowed("developer", false, "backup.view")).toBe(true);
    expect(allowed("developer", false, "backup.manage")).toBe(false);
    expect(allowed("admin", false, "database.dump")).toBe(true);
    expect(ROLES.indexOf("admin")).toBeGreaterThan(ROLES.indexOf("developer"));
  });
});

describe("the backup rate limit groups", () => {
  it("have the planned numbers", () => {
    expect(GROUPS["backup-write"]).toEqual({ max: 20, windowMs: 60_000 });
    expect(GROUPS["backup-test"]).toEqual({ max: 6, windowMs: 60_000 });
    expect(GROUPS["backup-run"]).toEqual({ max: 6, windowMs: 3_600_000 });
    expect(GROUPS.restore).toEqual({ max: 3, windowMs: 3_600_000 });
    expect(GROUPS.dump).toEqual({ max: 5, windowMs: 3_600_000 });
    expect(GROUPS["dump-project"]).toEqual({ max: 10, windowMs: 3_600_000 });
    expect(GROUPS["dump-file"]).toEqual({ max: 10, windowMs: 60_000 });
  });
});

describe("normaliseEndpoint", () => {
  it.each([
    ["https://abc.r2.cloudflarestorage.com", "https://abc.r2.cloudflarestorage.com"],
    ["https://abc.r2.cloudflarestorage.com/", "https://abc.r2.cloudflarestorage.com"],
    ["HTTPS://ABC.R2.Cloudflarestorage.com", "https://abc.r2.cloudflarestorage.com"],
    ["https://s3.example.org:9000", "https://s3.example.org:9000"],
    ["https://s3.example.org:443", "https://s3.example.org"],
  ])("%s", (raw, want) => expect(normaliseEndpoint(raw)).toBe(want));

  it.each([
    "",
    "http://s3.example.org",
    "https://",
    "https://u@s3.example.org",
    "https://u:p@s3.example.org",
    "https://s3.example.org/bucket",
    "https://s3.example.org/?x=1",
    "https://s3.example.org#f",
    "https://127.0.0.1",
    "https://10.1.2.3:9000",
    "https://[::1]",
    "https://localhost",
    "https://db",
    "https://panel.internal",
    "https://thing.local",
    "https://s3.example.org.",
    "https://a b.example.org",
    `https://${"a".repeat(300)}.example.org`,
    "ftp://s3.example.org",
    "s3.example.org",
  ])("refuses %j", (raw) => expect(normaliseEndpoint(raw)).toBeNull());
});

describe("bucket and prefix", () => {
  it("bucket names", () => {
    for (const ok of ["abc", "my-backups", "a.b.c", "x1-2y"])
      expect(validBucket(ok), ok).toBe(true);
    for (const bad of [
      "ab",
      "Abc",
      "-ab",
      "ab-",
      "a..b",
      "192.168.0.1",
      "a_b",
      "a".repeat(64),
      "a b",
    ]) {
      expect(validBucket(bad), bad).toBe(false);
    }
  });
  it("prefixes", () => {
    expect(normalisePrefix(undefined)).toBe("modulo/");
    expect(normalisePrefix("  ")).toBe("modulo/");
    expect(normalisePrefix("a")).toBe("a/");
    expect(normalisePrefix("a/b/")).toBe("a/b/");
    for (const bad of ["/a", "a//b", "a/../b", "..", "a b", "a?b", "é/", "a".repeat(200)]) {
      expect(normalisePrefix(bad), bad).toBeNull();
    }
  });
});

describe("sealedBytes", () => {
  const b64 = (n: number) => Buffer.alloc(n, 7).toString("base64");
  it("takes plausible sealed boxes only", () => {
    expect(sealedBytes(b64(88))).not.toBeNull();
    expect(sealedBytes(b64(87))).toBeNull(); // too short to hold the JSON
    expect(sealedBytes(b64(48 + 1024))).not.toBeNull();
    expect(sealedBytes(b64(48 + 1025))).toBeNull();
    expect(sealedBytes("not base64!")).toBeNull();
    expect(sealedBytes(`${b64(100)}=`)).toBeNull();
    expect(sealedBytes("")).toBeNull();
  });
});

describe("age recipients", () => {
  it("accepts a real key and rejects everything else", async () => {
    const { recipient, privateKey } = await generateAgeKey();
    expect(recipient).toMatch(/^age1[02-9ac-hj-np-z]{58}$/);
    expect(isAgeRecipient(recipient)).toBe(true);
    const flipped = `${recipient.slice(0, -1)}${recipient.endsWith("q") ? "p" : "q"}`;
    for (const bad of [
      "",
      "age1",
      "age1notvalid",
      flipped,
      privateKey,
      `${recipient} `,
      recipient.toUpperCase(),
    ]) {
      expect(isAgeRecipient(bad), bad.slice(0, 20)).toBe(false);
    }
  });

  it("fingerprints are 12 hex digits and equal the agent's (Go: backup.Fingerprint)", () => {
    // The same constant is asserted in agent/internal/backup/age_test.go.
    expect(recipientFingerprint("age1abc")).toBe("87a7f3079f95");
  });
});

describe("the browser's key pair", () => {
  it("is a real age key: it decrypts what is encrypted to its recipient", async () => {
    const k = await generateAgeKey();
    expect(k.privateKey).toMatch(/^AGE-SECRET-KEY-1[0-9A-Z]+$/);
    const e = new Encrypter();
    e.addRecipient(k.recipient);
    const ct = await e.encrypt("hello backups");
    const d = new Decrypter();
    d.addIdentity(k.privateKey);
    expect(await d.decrypt(ct, "text")).toBe("hello backups");
    const other = await generateAgeKey();
    expect(other.privateKey).not.toBe(k.privateKey);
  });

  it("the download is the age-keygen layout", async () => {
    const k = await generateAgeKey();
    const text = keyFileText(k, new Date("2026-12-10T00:00:00Z"));
    expect(text).toBe(
      `# created: 2026-12-10T00:00:00.000Z\n# public key: ${k.recipient}\n${k.privateKey}\n`,
    );
    expect(lastChars(k.privateKey)).toBe(k.privateKey.slice(-6));
  });
});

describe("the target body", () => {
  it("has defaults and keeps credentials optional", () => {
    const r = targetInput.safeParse({
      endpoint: "https://x.example.com",
      bucket: "abc",
      ageRecipient: "age1x",
    });
    expect(r.success).toBe(true);
    expect(r.success && r.data).toMatchObject({ includeRedis: false, enabled: true });
    expect(targetInput.safeParse({ bucket: "abc" }).success).toBe(false);
  });
});

describe("test error words", () => {
  it("every code the agent can record has a sentence, and unknown ones do not leak", () => {
    for (const c of [
      "not_configured",
      "auth_failed",
      "bucket_missing",
      "endpoint_unreachable",
      "upload_failed",
      "timeout",
      "interrupted",
      "recipient_invalid",
      "credentials_unreadable",
      "internal",
    ]) {
      expect(testErrorText(c), c).not.toBe(testErrorText("zzz_unknown"));
    }
    expect(testErrorText("zzz_unknown")).not.toContain("zzz");
    expect(testErrorText(null)).toBe(testErrorText(undefined));
  });
});
