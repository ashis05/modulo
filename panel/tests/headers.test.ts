import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { api } from "@server/app";
import { sameOrigin } from "@server/csrf";
import {
  CSP,
  cspWithS3,
  enforcing,
  PERMISSIONS_POLICY,
  s3Origin,
  securityHeaders,
  securityHeaderValues,
} from "@server/headers";
import { resetRateLimits } from "@server/ratelimit";
import { budget, cleanBlocked, cleanPath, logBudget, violationsFrom } from "@server/routes/csp";
import { mountSpa } from "@server/spa";
import { Hono } from "hono";
import {
  afterEach,
  beforeAll,
  beforeEach,
  describe,
  expect,
  it,
  type MockInstance,
  vi,
} from "vitest";
import { fileCount, ownerOffenders } from "./owner-scan";

const ALWAYS = [
  "Reporting-Endpoints",
  "Permissions-Policy",
  "Cross-Origin-Opener-Policy",
  "Cross-Origin-Resource-Policy",
];

function expectAll(res: Response, enforce = false) {
  const name = enforce ? "Content-Security-Policy" : "Content-Security-Policy-Report-Only";
  const other = enforce ? "Content-Security-Policy-Report-Only" : "Content-Security-Policy";
  expect(res.headers.get(name)).toBe(CSP);
  expect(res.headers.get(other)).toBeNull();
  for (const h of ALWAYS) expect(res.headers.get(h), h).toBeTruthy();
  expect(res.headers.get("Cross-Origin-Opener-Policy")).toBe("same-origin");
  expect(res.headers.get("Cross-Origin-Resource-Policy")).toBe("same-origin");
}

describe("the policy string", () => {
  const directive = (name: string) =>
    CSP.split("; ")
      .find((d) => d.startsWith(`${name} `))
      ?.slice(name.length + 1) ?? "";

  it("never allows inline script or eval in script-src", () => {
    const tokens = directive("script-src").split(" ");
    expect(tokens).toContain("'self'");
    expect(tokens).not.toContain("'unsafe-inline'");
    expect(tokens).not.toContain("'unsafe-eval'");
    expect(tokens).not.toContain("*");
    const external = tokens.filter((t) => t.startsWith("http") || t === "data:");
    expect(external).toEqual(["https://static.cloudflareinsights.com"]);
  });
  it("starts from default-src 'none' and locks frames, base, objects", () => {
    expect(directive("default-src")).toBe("'none'");
    expect(directive("frame-ancestors")).toBe("'none'");
    expect(directive("base-uri")).toBe("'none'");
    expect(directive("object-src")).toBe("'none'");
    expect(directive("connect-src")).toBe("'self' https://cloudflareinsights.com");
  });
  it("keeps 'unsafe-inline' out of everything but style elements", () => {
    for (const d of CSP.split("; ")) {
      if (d.startsWith("style-src-elem ")) continue;
      expect(d, d).not.toContain("unsafe-inline");
    }
  });
  it("points reports at the panel's own endpoint", () => {
    expect(directive("report-uri")).toBe("/api/csp-report");
    expect(directive("report-to")).toBe("csp");
  });
  it("switches off the powerful browser features", () => {
    for (const f of ["camera", "microphone", "geolocation", "payment", "usb"]) {
      expect(PERMISSIONS_POLICY).toContain(`${f}=()`);
    }
  });
});

describe("report-only by default, enforcing on CSP_ENFORCE=1", () => {
  it("decides from the environment", () => {
    expect(enforcing({})).toBe(false);
    expect(enforcing({ CSP_ENFORCE: "0" })).toBe(false);
    expect(enforcing({ CSP_ENFORCE: "true" })).toBe(false);
    expect(enforcing({ CSP_ENFORCE: "1" })).toBe(true);
  });
  it("names the header accordingly", () => {
    expect(Object.keys(securityHeaderValues(false))).toContain(
      "Content-Security-Policy-Report-Only",
    );
    expect(Object.keys(securityHeaderValues(true))).toContain("Content-Security-Policy");
    expect(Object.keys(securityHeaderValues(true))).not.toContain(
      "Content-Security-Policy-Report-Only",
    );
  });
});

describe("headers on responses", () => {
  afterEach(() => vi.unstubAllEnvs());

  it("API route", async () => {
    expectAll(await api.request("/api/health"));
  });
  it("the SPA index, a static file and a 404", async () => {
    const root = mkdtempSync(join(tmpdir(), "spa-"));
    const html = "<!doctype html><title>x</title>";
    writeFileSync(join(root, "index.html"), html);
    writeFileSync(join(root, "a.txt"), "hi");
    const app = new Hono();
    app.use(securityHeaders);
    app.route("/", api);
    mountSpa(app, root, html);
    for (const path of ["/", "/projects/x", "/a.txt"]) {
      const res = await app.request(path);
      expect(res.status, path).toBe(200);
      expectAll(res);
    }
    // An unknown API path under the outer app (no gate): the SPA's own 404.
    const bare = new Hono();
    bare.use(securityHeaders);
    const miss = await bare.request("/nope");
    expect(miss.status).toBe(404);
    expectAll(miss);
  });
  it("an error response", async () => {
    const app = new Hono();
    app.use(securityHeaders);
    app.get("/boom", () => {
      throw new Error("boom");
    });
    const res = await app.request("/boom");
    expect(res.status).toBe(500);
    expectAll(res);
  });
  it("enforcing mode renames the CSP header", async () => {
    vi.stubEnv("CSP_ENFORCE", "1");
    expectAll(await api.request("/api/health"), true);
  });
});

describe("the built SPA", () => {
  // Builds the current source into a temp folder (a stale dist/ would prove
  // nothing), so `make test` needs no earlier build step.
  const out = mkdtempSync(join(tmpdir(), "spa-build-"));
  beforeAll(() => {
    execFileSync("pnpm", ["exec", "vite", "build", "--outDir", out, "--emptyOutDir"], {
      cwd: fileURLToPath(new URL("..", import.meta.url)),
      stdio: "pipe",
      // A real production build: under the runner's NODE_ENV=test, Vite emits dev JSX
      // that embeds absolute source paths (home directories) in the bundle.
      env: { ...process.env, NODE_ENV: "production" },
    });
  }, 120_000);

  it("no file of the build has a configured installation word (names, hosts)", () => {
    expect(fileCount(out)).toBeGreaterThan(0);
    expect(ownerOffenders(out)).toEqual([]);
  });

  it("index.html has no inline script, no inline event handlers, no style tags", () => {
    const html = readFileSync(join(out, "index.html"), "utf8");
    const scripts = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)];
    expect(scripts.length).toBeGreaterThan(0);
    for (const [tag, attrs, body] of scripts) {
      expect(attrs, tag).toMatch(/\bsrc=/);
      expect((body ?? "").trim(), tag).toBe("");
    }
    expect(html).not.toMatch(/\son[a-z]+\s*=/i);
    expect(html).not.toMatch(/javascript:/i);
    expect(html).not.toMatch(/<style\b/i);
  });
});

describe("POST /api/csp-report", () => {
  const legacy = {
    "csp-report": {
      "document-uri": "https://modulo.platform.test/projects/x/apps?token=SECRET",
      "violated-directive": "script-src-elem",
      "effective-directive": "script-src-elem",
      "blocked-uri": "https://evil.test/a.js?key=SECRET#frag",
      "original-policy": "default-src 'none'",
      "script-sample": "alert('SECRET')",
    },
  };
  const modern = [
    {
      type: "csp-violation",
      url: "https://modulo.platform.test/",
      body: {
        effectiveDirective: "img-src",
        blockedURL: "https://avatars.example/x.png?s=1",
        documentURL: "https://modulo.platform.test/account?q=SECRET",
        sample: "SECRET",
      },
    },
    { type: "deprecation", body: {} },
  ];
  const post = (body: unknown, type = "application/csp-report", raw?: string) =>
    api.request("/api/csp-report", {
      method: "POST",
      headers: { "content-type": type },
      body: raw ?? JSON.stringify(body),
    });

  let warn: MockInstance<typeof console.warn>;
  beforeEach(() => {
    budget.reset();
    resetRateLimits();
    warn = vi.spyOn(console, "warn").mockImplementation(() => {});
  });
  afterEach(() => warn.mockRestore());

  const logged = () => warn.mock.calls.map((c) => String(c[0]));

  it("logs directive, blocked URI and path only (legacy format), replies empty", async () => {
    const res = await post(legacy);
    expect(res.status).toBe(204);
    expect(await res.text()).toBe("");
    expect(logged()).toEqual([
      "csp-violation directive=script-src-elem blocked=https://evil.test/a.js path=/projects/x/apps",
    ]);
  });
  it("accepts application/reports+json and ignores other report types", async () => {
    const res = await post(modern, "application/reports+json; charset=utf-8");
    expect(res.status).toBe(204);
    expect(logged()).toEqual([
      "csp-violation directive=img-src blocked=https://avatars.example/x.png path=/account",
    ]);
  });
  it("never logs the query string, fragment, sample or policy", async () => {
    await post(legacy);
    await post(modern, "application/reports+json");
    for (const line of logged()) {
      expect(line).not.toMatch(/SECRET|key=|frag|alert|default-src/);
    }
  });
  it("needs no session (no cookie, no origin)", async () => {
    expect((await post(legacy)).status).toBe(204);
  });
  it("refuses a body over 4 KB", async () => {
    const big = { ...legacy, pad: "x".repeat(5000) };
    const res = await post(big);
    expect(res.status).toBe(413);
    expect(logged()).toEqual([]);
  });
  it("refuses other content types, bad JSON and unknown shapes without logging", async () => {
    expect((await post(legacy, "application/json")).status).toBe(415);
    expect((await post(legacy, "text/plain")).status).toBe(415);
    expect((await post(null, "application/csp-report", "{nope")).status).toBe(400);
    expect((await post({ hello: "world" })).status).toBe(400);
    expect((await post([{ type: "other", body: {} }], "application/reports+json")).status).toBe(
      400,
    );
    expect(logged()).toEqual([]);
  });
  it("never echoes the request", async () => {
    const res = await post(legacy);
    expect(await res.text()).not.toContain("SECRET");
    const bad = await post(null, "application/csp-report", '{"x":"SECRET"');
    expect(await bad.text()).not.toContain("SECRET");
  });
  it("logs at most 20 a minute", async () => {
    for (let i = 0; i < 30; i++) await post(legacy);
    expect(logged()).toHaveLength(20);
  });
  it("answers 429 with Retry-After from the 31st report from one client, logging nothing", async () => {
    for (let i = 0; i < 30; i++) await post(legacy);
    warn.mockClear();
    const res = await post(legacy);
    expect(res.status).toBe(429);
    expect(Number(res.headers.get("Retry-After"))).toBeGreaterThanOrEqual(1);
    expect(logged()).toEqual([]);
  });
  it("a GET is not a route here", async () => {
    // GET falls through to the gate (needs a session), never to the handler.
    const res = await api.request("/api/csp-report", { method: "GET" });
    expect([401, 404, 405]).toContain(res.status);
  });
});

describe("csp report helpers", () => {
  it("strips query and fragment, keeps keywords, bounds length", () => {
    expect(cleanBlocked("https://a.test/p/q?x=1#y")).toBe("https://a.test/p/q");
    expect(cleanBlocked("inline")).toBe("inline");
    expect(cleanBlocked("eval")).toBe("eval");
    expect(cleanBlocked("data:text/html;base64,AAAA")).toBe("data:");
    expect(cleanBlocked(`https://a.test/${"p".repeat(500)}`).length).toBeLessThanOrEqual(103);
    expect(cleanBlocked("not a url at all")).toBe("unparsable");
    expect(cleanBlocked(undefined)).toBe("unknown");
  });
  it("cleans the document path", () => {
    expect(cleanPath("https://x.test/a/b?c=d")).toBe("/a/b");
    expect(cleanPath("https://x.test/%0Aevil")).not.toMatch(/[\r\n]/);
    expect(cleanPath("nope")).toBe("unparsable");
  });
  it("parses both shapes and rejects junk", () => {
    expect(violationsFrom({ nope: 1 })).toEqual([]);
    expect(violationsFrom("x")).toEqual([]);
  });
  it("the budget window slides", () => {
    const b = logBudget(2, 1000);
    expect([b.take(0), b.take(1), b.take(2)]).toEqual([true, true, false]);
    expect(b.take(1500)).toBe(true);
  });
});

describe("the report endpoint is exempt from the cross-site guard, nothing else new is", () => {
  const PANEL = "https://panel.platform.test";
  it("lets a report through without Origin", () => {
    expect(sameOrigin("POST", "/api/csp-report", undefined, undefined, PANEL)).toBe(true);
  });
  it("still guards look-alike paths", () => {
    for (const p of ["/api/csp-report/x", "/api/csp-reports", "/api/x/csp-report"]) {
      expect(sameOrigin("POST", p, "https://evil.platform.test", undefined, PANEL), p).toBe(false);
    }
  });
});

describe("the crate file browser's S3 origin", () => {
  it("is added to img-src and connect-src only, and only when the domain is known", () => {
    expect(s3Origin({ APP_DOMAIN: "" } as NodeJS.ProcessEnv)).toBeNull();
    expect(s3Origin({ APP_DOMAIN: "evil.com/x" } as NodeJS.ProcessEnv)).toBeNull();
    expect(cspWithS3(null)).toBe(CSP);
    const origin = s3Origin({ APP_DOMAIN: "Example.COM" } as NodeJS.ProcessEnv);
    expect(origin).toBe("https://s3.example.com");
    const withS3 = cspWithS3(origin);
    const of = (name: string) =>
      withS3
        .split("; ")
        .find((d) => d.startsWith(`${name} `))
        ?.split(" ") ?? [];
    expect(of("img-src")).toContain("https://s3.example.com");
    expect(of("connect-src")).toContain("https://s3.example.com");
    for (const d of ["script-src", "frame-src", "default-src", "style-src", "object-src"]) {
      expect(of(d).join(" ")).not.toContain("s3.example.com");
    }
    expect(securityHeaderValues(true, origin)["Content-Security-Policy"]).toBe(withS3);
  });
});
