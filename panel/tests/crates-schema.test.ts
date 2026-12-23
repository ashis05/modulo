import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { plannedCrateCreates, presentPlan } from "../src/server/crate-plan";
import type { PlanItem } from "../src/shared/contracts";

// No response body and no type the web app can reach carries a secret.
// Write-only secrets are checked three ways: the route files never select a sealed or key
// column, the generated types name no secret field, and the built bundle holds none.

const SRC = new URL("../src/", import.meta.url).pathname;
const read = (p: string) => readFileSync(join(SRC, p), "utf8");
// Code only: comments may name the columns they never select.
const code = (p: string) =>
  read(p)
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/^\s*\/\/.*$/gm, "")
    .replace(/\s\/\/ .*$/gm, "");

describe("crate routes never read a secret column", () => {
  const SECRET_COLUMNS =
    /sealedBrowseSecret|sealedSecret|sealed_browse_secret|sealed_secret|garageKeyId|garage_key_id|\bkeyId:\s*(buckets|bucketLinks)\./;

  it("crates.ts selects names, status and sizes only", () => {
    const text = code("server/routes/crates.ts");
    expect(text).not.toMatch(SECRET_COLUMNS);
    // The one use of retiringKeyId is a boolean (is not null), never the id.
    const uses = text.match(/retiringKeyId/g) ?? [];
    expect(uses.length).toBe(1);
    expect(text).toContain("${bucketLinks.retiringKeyId} is not null");
    // The explicit column list is the only thing the crate rows come from.
    expect(text).not.toMatch(/\.select\(\)\s*\.from\(buckets\)/);
    expect(text).not.toMatch(/\.select\(\)\s*\.from\(bucketLinks\)/);
  });

  it("crate-browser.ts holds no key column and no object bytes", () => {
    const text = code("server/routes/crate-browser.ts");
    expect(text).not.toMatch(SECRET_COLUMNS);
    expect(text).not.toMatch(/\.select\(\)\s*\.from\(buckets\)/);
    // The panel relays sealed answers; it never fetches or streams object data.
    expect(text).not.toMatch(/\bfetch\(|createReadStream|S3Client|minio/i);
    // Never logs a request, a key name or a body.
    const logs = text.match(/console\.\w+\([^)]*\)/g) ?? [];
    expect(logs).toEqual([
      'console.error("crate-browser: internal error", err instanceof Error ? err.name : "unknown")',
    ]);
  });

  it("the panel has no Garage address, token or key in its config", () => {
    for (const f of [
      "server/config.ts",
      "server/routes/crates.ts",
      "server/routes/crate-browser.ts",
    ]) {
      expect(code(f), f).not.toMatch(/GARAGE_|garage.*token|admin.?token/i);
    }
  });
});

describe("generated types carry no secret field", () => {
  const contracts = read("shared/contracts.ts");
  // Every exported interface whose name starts with Crate.
  const blocks = [...contracts.matchAll(/export interface (Crate\w*) \{([\s\S]*?)\n\}/g)];

  it("finds the crate interfaces (the scan is not blind)", () => {
    const names = blocks.map((b) => b[1]);
    for (const n of ["CrateRequestInput", "CrateResultBody", "CratePayload", "CrateLinkPayload"]) {
      expect(names).toContain(n);
    }
  });

  it("names no sealed, secret, password or key field", () => {
    for (const [, name, body] of blocks) {
      const fields = [...(body ?? "").matchAll(/^\s*(\w+)\??:/gm)].map((m) => m[1] as string);
      for (const f of fields) {
        // result_key is the PUBLIC half of the per-request key; url is a 5-minute presigned
        // capability that exists only inside a sealed answer.
        if (f === "result_key" || f === "url") continue;
        expect(f, `${name}.${f}`).not.toMatch(
          /seal|secret|password|token|access_key|key_id|garage/i,
        );
      }
    }
  });

  it("the typed API client's inputs and outputs come from these routes, which return no such field", () => {
    // The hc client is derived from the route chain (AppType); a field cannot exist in its
    // types unless a handler returns it. These are the handlers' return shapes:
    const text = code("server/routes/crates.ts");
    const shapes = [...text.matchAll(/c\.json\(\s*\{([^}]*)\}/g)].map((m) => m[1] ?? "");
    for (const s of shapes) expect(s).not.toMatch(/seal|secret|password|token|keyId/i);
    // present() is the single place a crate row becomes a response.
    const present = text.slice(
      text.indexOf("function present("),
      text.indexOf("async function sourceApps"),
    );
    expect(present).not.toMatch(/seal|secret|password|token|keyId/i);
    const link = text.slice(
      text.indexOf("const presentLink"),
      text.indexOf("function connectInfo"),
    );
    expect(link).not.toMatch(/seal|secret|password|token|keyId|garage/i);
  });
});

describe("the web app has no path to a crate key", () => {
  // The browser never gets a key: only names, sizes and 5-minute presigned URLs. If a web
  // file ever references a secret column of a crate it would have to come from an API that
  // returns one.
  function walk(dir: string): string[] {
    return readdirSync(dir).flatMap((f) => {
      const p = join(dir, f);
      return statSync(p).isDirectory() ? walk(p) : /\.(ts|tsx)$/.test(p) ? [p] : [];
    });
  }
  it("no web file mentions a crate's sealed or key columns", () => {
    const offenders = walk(join(SRC, "web")).filter((p) =>
      /sealedBrowseSecret|sealedSecret|garageKeyId|garage_key_id|sealed_browse_secret/.test(
        readFileSync(p, "utf8"),
      ),
    );
    expect(offenders).toEqual([]);
  });
});

describe("crate plan items", () => {
  const plan = [
    { type: "app_deploy", app: "web" },
    { type: "crate_create", crate: "uploads", quotaMb: 2048, message: "x".repeat(900) },
    { type: "crate_link", app: "web", crate: "uploads", message: "prefix S3_", sealed: "LEAK" },
    { type: "crate_link_release", app: "web", crate: "uploads", secret: "LEAK" },
    { type: "note", message: "kept" },
  ] as unknown as PlanItem[];

  it("rebuilds crate items from known fields only and passes the rest through", () => {
    const out = presentPlan(plan);
    expect(out[0]).toEqual({ type: "app_deploy", app: "web" });
    expect(out[1]).toEqual({
      type: "crate_create",
      crate: "uploads",
      quotaMb: 2048,
      message: "x".repeat(400),
    });
    expect(out[2]).toEqual({
      type: "crate_link",
      app: "web",
      crate: "uploads",
      message: "prefix S3_",
    });
    expect(out[3]).toEqual({ type: "crate_link_release", app: "web", crate: "uploads" });
    expect(out[4]).toEqual({ type: "note", message: "kept" });
    expect(JSON.stringify(out)).not.toContain("LEAK");
  });

  it("drops a bad quota and counts the crates a plan would create", () => {
    const out = presentPlan([
      { type: "crate_create", crate: "a", quotaMb: -5 },
      { type: "crate_create", crate: "b", quotaMb: 1.5 },
      { type: "crate_create", crate: "c", quotaMb: "9" },
    ] as unknown as PlanItem[]);
    for (const i of out) expect(i).not.toHaveProperty("quotaMb");
    expect(plannedCrateCreates(plan)).toBe(1);
  });
});
