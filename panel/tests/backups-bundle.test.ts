import { execFileSync } from "node:child_process";
import { mkdtempSync, readdirSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { CSP } from "@server/headers";
import { beforeAll, describe, expect, it } from "vitest";

// The web bundle that carries the age library needs no eval and no
// `new Function`, so the page's CSP (no 'unsafe-eval') stays as it is. Builds the
// current source into a temp folder, like the SPA test in headers.test.ts.
describe("the built web bundle", () => {
  const out = mkdtempSync(join(tmpdir(), "backups-bundle-"));
  const files: Record<string, string> = {};
  beforeAll(() => {
    execFileSync("pnpm", ["exec", "vite", "build", "--outDir", out, "--emptyOutDir"], {
      cwd: fileURLToPath(new URL("..", import.meta.url)),
      stdio: "pipe",
    });
    for (const f of readdirSync(join(out, "assets"))) {
      if (f.endsWith(".js")) files[f] = readFileSync(join(out, "assets", f), "utf8");
    }
  }, 120_000);

  it("holds the age library in a chunk of its own, so the main bundle does not grow", () => {
    const withAge = Object.entries(files).filter(([, src]) => src.includes("AGE-SECRET-KEY-"));
    expect(withAge.length).toBeGreaterThan(0);
    const index = readFileSync(join(out, "index.html"), "utf8");
    for (const [name] of withAge) {
      // Not loaded by the page up front: no <script> or modulepreload names it.
      expect(index, name).not.toContain(name);
    }
  });

  it("has no eval and no Function constructor in the age library's chunk", () => {
    const withAge = Object.entries(files).filter(([, src]) => src.includes("AGE-SECRET-KEY-"));
    for (const [name, src] of withAge) {
      expect(src, name).not.toMatch(/(^|[^.\w$])eval\s*\(/);
      expect(src, name).not.toMatch(/new\s+Function\s*\(/);
      expect(src, name).not.toMatch(/(^|[^.\w$])Function\s*\(\s*["'`]/);
    }
  });

  it("keeps the CSP as it was: libsodium's WebAssembly allowed, no unsafe-eval, only the Cloudflare Web Analytics beacon and GitHub avatars external", () => {
    expect(CSP).toBe(
      "default-src 'none'; script-src 'self' 'wasm-unsafe-eval' https://static.cloudflareinsights.com; style-src 'self'; style-src-elem 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' https://avatars.githubusercontent.com; connect-src 'self' https://cloudflareinsights.com; manifest-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'; report-uri /api/csp-report; report-to csp",
    );
    expect(CSP).not.toMatch(/(^|[ ;])'unsafe-eval'/);
  });
});
