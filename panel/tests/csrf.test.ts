import { describe, expect, it } from "vitest";
import { sameOrigin } from "../src/server/csrf";

const PANEL = "https://panel.platform.test";
const ok = (method: string, path: string, origin?: string, site?: string) =>
  sameOrigin(method, path, origin, site, PANEL);

describe("cross-site request guard", () => {
  it("accepts the panel's own origin", () => {
    expect(ok("POST", "/api/projects/x/databases/main/restart", PANEL)).toBe(true);
    expect(ok("DELETE", "/api/projects/x", PANEL, "same-origin")).toBe(true);
  });
  it("refuses an app on a sibling subdomain (same-site)", () => {
    expect(
      ok("POST", "/api/projects/x/databases/main/rotate-password", "https://evil.platform.test"),
    ).toBe(false);
    expect(ok("POST", "/api/x", undefined, "same-site")).toBe(false);
  });
  it("refuses a missing Origin without Sec-Fetch-Site: same-origin", () => {
    expect(ok("POST", "/api/x")).toBe(false);
    expect(ok("POST", "/api/x", undefined, "cross-site")).toBe(false);
    expect(ok("POST", "/api/x", undefined, "none")).toBe(false);
  });
  it("accepts a missing Origin when the browser says same-origin", () => {
    expect(ok("POST", "/api/x", undefined, "same-origin")).toBe(true);
  });
  it("refuses Origin: null and look-alikes", () => {
    expect(ok("POST", "/api/x", "null")).toBe(false);
    expect(ok("POST", "/api/x", "http://panel.platform.test")).toBe(false);
    expect(ok("POST", "/api/x", "https://panel.platform.test.evil.test")).toBe(false);
  });
  it("leaves reads alone", () => {
    for (const m of ["GET", "HEAD", "OPTIONS"]) {
      expect(ok(m, "/api/me", "https://evil.test")).toBe(true);
    }
  });
  it("exempts only the GitHub webhook", () => {
    expect(ok("POST", "/api/github/webhook")).toBe(true);
    expect(ok("POST", "/api/github/webhook/x")).toBe(false);
    expect(ok("POST", "/api/auth/sign-out")).toBe(false);
  });
});
