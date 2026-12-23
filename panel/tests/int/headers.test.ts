import { api } from "@server/app";
import { cspWithS3, s3Origin } from "@server/headers";
import { afterEach, describe, expect, it, vi } from "vitest";
import { makeUser } from "./helpers";

// Through the real gate and the cross-site guard: the headers ride on 200, 401
// and error answers, and the report endpoint works with no session and no Origin.

describe("security headers behind the gate", () => {
  afterEach(() => vi.restoreAllMocks());

  it("are on /api/me for a signed-in user and for a stranger", async () => {
    const u = await makeUser();
    for (const res of [
      await api.request("/api/me", {
        headers: { cookie: u.cookie, origin: process.env.BETTER_AUTH_URL ?? "" },
      }),
      await api.request("/api/me"), // 401: no session
    ]) {
      expect(res.headers.get("Content-Security-Policy-Report-Only")).toBe(cspWithS3(s3Origin()));
      expect(res.headers.get("Cross-Origin-Opener-Policy")).toBe("same-origin");
      expect(res.headers.get("Cross-Origin-Resource-Policy")).toBe("same-origin");
      expect(res.headers.get("Permissions-Policy")).toContain("camera=()");
      expect(res.headers.get("Reporting-Endpoints")).toBe('csp="/api/csp-report"');
    }
    expect((await api.request("/api/me")).status).toBe(401);
  });

  it("let a CSP report in with no session, no cookie and no Origin", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const res = await api.request("/api/csp-report", {
      method: "POST",
      headers: { "content-type": "application/csp-report" },
      body: JSON.stringify({
        "csp-report": {
          "effective-directive": "img-src",
          "blocked-uri": "https://x.test/a.png?q=1",
          "document-uri": "https://modulo.platform.test/projects?x=1",
        },
      }),
    });
    expect(res.status).toBe(204);
    expect(warn).toHaveBeenCalledWith(
      "csp-violation directive=img-src blocked=https://x.test/a.png path=/projects",
    );
  });
});
