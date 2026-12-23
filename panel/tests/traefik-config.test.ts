import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

// The panel router must stay restricted to cloudflared's network: Traefik's web
// entrypoint is also reachable from every app network (see panel.yml). These
// read the files as text, so the rule cannot silently disappear.
const read = (p: string) => readFileSync(fileURLToPath(new URL(p, import.meta.url)), "utf8");
const strip = (s: string) =>
  s
    .split("\n")
    .filter((l) => !l.trim().startsWith("#"))
    .join("\n");

describe("deploy/traefik", () => {
  const panel = strip(read("../../deploy/traefik/dynamic/panel.yml"));
  const stat = strip(read("../../deploy/traefik/traefik.yml"));

  it("panel router rule has Host and a ClientIP restriction", () => {
    const rules = [...panel.matchAll(/^\s*rule:\s*(.+)$/gm)].map((m) => m[1] ?? "");
    expect(rules.length).toBeGreaterThanOrEqual(1);
    expect(rules.some((r) => /Host\(`\{\{ env "MODULO_PANEL_HOST" \}\}`\)/.test(r))).toBe(true);
    for (const rule of rules) {
      expect(rule).toMatch(/&&\s*ClientIP\(`\d+\.\d+\.\d+\.\d+\/\d+`\)/);
    }
  });

  it("the ClientIP range and the entrypoint's trustedIPs are the same CIDR", () => {
    const cidr = /ClientIP\(`([^`]+)`\)/.exec(panel)?.[1];
    expect(cidr).toBeTruthy();
    const trusted = /trustedIPs:\s*\n((?:\s+-\s*\S+\n?)+)/.exec(stat)?.[1] ?? "";
    expect(trusted).toContain(cidr);
  });

  it("the web entrypoint does not trust every forwarded header", () => {
    expect(stat).not.toMatch(/insecure:\s*true/);
  });

  it("compose passes TRUSTED_PROXIES to the panel, empty by default", () => {
    expect(read("../../deploy/compose.yml")).toMatch(/TRUSTED_PROXIES: \$\{TRUSTED_PROXIES:-\}/);
  });
});

describe("rate limit wiring", () => {
  const src = (p: string) => read(`../src/server/${p}`);
  const wired: Array<[string, string]> = [
    ["app.ts", 'limit("auth", "ip")'],
    ["app.ts", ".use(writeLimit)"],
    ["routes/csp.ts", 'limit("csp-report", "ip")'],
    ["routes/obs.ts", 'limit("logsearch", "user")'],
    ["routes/obs.ts", 'limit("logtail", "user")'],
    ["routes/db-browser.ts", 'limit("dbread", "user")'],
    ["routes/db-browser.ts", 'limit("dbwrite", "user")'],
    ["routes/apps.ts", 'limit("build", "user")'],
    ["routes/deployments.ts", 'limit("build-project", "project")'],
    ["routes/env.ts", 'limit("envwrite", "user")'],
    ["routes/dbaccess.ts", 'limit("access-login", "user")'],
    ["routes/dbaccess.ts", 'limit("access-window", "user")'],
    ["github/webhook.ts", 'consume("webhook"'],
  ];
  for (const [file, needle] of wired) {
    it(`${file} has ${needle}`, () => expect(src(file)).toContain(needle));
  }

  it("the webhook checks the signature before the limit", () => {
    const s = src("github/webhook.ts");
    expect(s.indexOf("validSignature(c.req")).toBeGreaterThan(0);
    expect(s.indexOf("validSignature(c.req")).toBeLessThan(s.indexOf('consume("webhook"'));
  });
});
