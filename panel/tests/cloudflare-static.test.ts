import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

// The panel never talks to Cloudflare and never holds a Cloudflare credential.
const SRC = join(__dirname, "..", "src");

function files(dir: string): string[] {
  return readdirSync(dir).flatMap((n) => {
    const p = join(dir, n);
    return statSync(p).isDirectory() ? files(p) : /\.(ts|tsx)$/.test(n) ? [p] : [];
  });
}

describe("the panel and Cloudflare", () => {
  const all = files(SRC).filter((f) => !f.endsWith("shared/contracts.ts"));
  it("has no Cloudflare API host or client import", () => {
    expect(all.length).toBeGreaterThan(20);
    for (const f of all) {
      const text = readFileSync(f, "utf8");
      expect(text, f).not.toMatch(/api\.cloudflare\.com/i);
      expect(text, f).not.toMatch(/from\s+["'](cloudflare|@cloudflare\/[^"']*)["']/);
    }
  });
  it("reads no Cloudflare credential from its environment (only the CF_CONFIGURED flag)", () => {
    for (const f of all) {
      const text = readFileSync(f, "utf8");
      for (const m of text.matchAll(/process\.env\.(CF_[A-Z_]+|CLOUDFLARE[A-Z_]*)/g)) {
        expect(m[1], f).toBe("CF_CONFIGURED");
      }
    }
  });
});
