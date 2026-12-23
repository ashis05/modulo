import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it } from "vitest";
import { hostSuffix, loginInput, windowInput } from "../src/server/routes/dbaccess";

const box = (n: number) => Buffer.alloc(n, 7).toString("base64");

describe("desktop access input", () => {
  it("accepts a plausible sealed box and refuses junk", () => {
    const ok = (s: string, access = "read") =>
      loginInput.safeParse({ access, sealed_verifier: s }).success;
    expect(ok(box(48 + 130))).toBe(true);
    expect(ok(box(48 + 64))).toBe(true);
    expect(ok(box(48 + 63))).toBe(false); // too short for even a SHA-256 hex digest
    expect(ok(box(48 + 513))).toBe(false);
    expect(ok("")).toBe(false);
    expect(ok("not base64!")).toBe(false);
    expect(ok(`${box(180)}\n`)).toBe(false);
    expect(ok(box(180).slice(0, -1))).toBe(false);
    expect(ok(box(180), "admin")).toBe(false);
    expect(loginInput.safeParse({ access: "read" }).success).toBe(false);
  });

  it("window length: whole minutes 15 to 1440, default 60", () => {
    const ttl = (v: unknown) => windowInput.safeParse({ ttl_minutes: v });
    expect(windowInput.parse({}).ttl_minutes).toBe(60);
    expect(ttl(15).success).toBe(true);
    expect(ttl(1440).success).toBe(true);
    for (const bad of [14, 1441, 0, -60, 60.5, "60", null, Number.NaN, Number.POSITIVE_INFINITY]) {
      expect(ttl(bad).success, String(bad)).toBe(false);
    }
  });
});

describe("desktop access configuration flag", () => {
  const prev = process.env.DESKTOP_ACCESS_HOST_SUFFIX;
  afterEach(() => {
    if (prev === undefined) delete process.env.DESKTOP_ACCESS_HOST_SUFFIX;
    else process.env.DESKTOP_ACCESS_HOST_SUFFIX = prev;
  });
  it("is on only for a valid domain, lower-cased", () => {
    const set = (v: string | undefined) => {
      if (v === undefined) delete process.env.DESKTOP_ACCESS_HOST_SUFFIX;
      else process.env.DESKTOP_ACCESS_HOST_SUFFIX = v;
      return hostSuffix();
    };
    expect(set(undefined)).toBeNull();
    expect(set("")).toBeNull();
    expect(set("platform")).toBeNull();
    expect(set("-a.com")).toBeNull();
    expect(set("a b.com")).toBeNull();
    expect(set("x.com/evil")).toBeNull();
    expect(set(" Platform.TEST ")).toBe("platform.test");
  });
});

describe("desktop access source", () => {
  const src = readFileSync(new URL("../src/server/routes/dbaccess.ts", import.meta.url), "utf8");
  it("never selects the verifier or its key", () => {
    expect(src).not.toMatch(/dbLogins\.sealedVerifier/);
    expect(src).not.toMatch(/dbLogins\.keyId/);
    // It is only ever written, as a column key of insert/update values.
    expect(src.match(/sealedVerifier:/g)?.length).toBe(2);
  });
  it("starts every route with requireCan, before any validation", () => {
    const routes = src.match(/\.(get|put|post|delete)\(\n\s+"\/projects[^\n]*\n\s+(\w+)\(/g) ?? [];
    expect(routes).toHaveLength(6);
    for (const r of routes) expect(r).toContain("requireCan(");
  });
  it("logs nothing", () => {
    expect(src).not.toMatch(/console\./);
  });
});
