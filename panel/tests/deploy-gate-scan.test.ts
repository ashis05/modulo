import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, relative } from "node:path";
import { describe, expect, it } from "vitest";

// Every insert into builds or deployments, and every build or deploy job,
// goes through gatedDeploy() in src/server/deploy-gate.ts. A new entry point that
// inserts them itself would skip the approval, so this test fails on it. Allowed
// elsewhere: nothing in the panel (the agent's change_apply is Go code).
const ROOT = new URL("../src/server/", import.meta.url).pathname;
const ALLOWED = new Set(["deploy-gate.ts"]);
// db/generated is drizzle's own output.
const SKIP = (p: string) => p.startsWith("db/generated/");

const PATTERNS = [
  /\.insert\(\s*builds\s*\)/,
  /\.insert\(\s*deployments\s*\)/,
  /type:\s*["'](build|deploy)["']/,
  /insert\s+into\s+["']?(builds|deployments)\b/i,
  /["'](build|deploy)["']\s*,\s*payload/, // a queue("build", payload) style helper
];

function walk(dir: string): string[] {
  return readdirSync(dir).flatMap((f) => {
    const p = join(dir, f);
    return statSync(p).isDirectory() ? walk(p) : p.endsWith(".ts") ? [p] : [];
  });
}

describe("deploy gate", () => {
  it("is the only code that inserts builds, deployments and their jobs", () => {
    const offenders: string[] = [];
    for (const file of walk(ROOT)) {
      const rel = relative(ROOT, file);
      if (ALLOWED.has(rel) || SKIP(rel)) continue;
      const text = readFileSync(file, "utf8");
      for (const re of PATTERNS) if (re.test(text)) offenders.push(`${rel}: ${re}`);
    }
    expect(offenders).toEqual([]);
  });

  it("still finds the inserts in the gate itself (the scan is not blind)", () => {
    const text = readFileSync(join(ROOT, "deploy-gate.ts"), "utf8");
    expect(PATTERNS.filter((re) => re.test(text)).length).toBeGreaterThanOrEqual(3);
  });
});
