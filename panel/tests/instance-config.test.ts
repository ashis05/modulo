import { githubAppInstallUrl, instance } from "@server/config";
import { afterEach, describe, expect, it, vi } from "vitest";

afterEach(() => vi.unstubAllEnvs());

describe("instance config", () => {
  it("throws in production when APP_DOMAIN is missing", () => {
    vi.stubEnv("NODE_ENV", "production");
    vi.stubEnv("APP_DOMAIN", "");
    expect(() => instance()).toThrow(/APP_DOMAIN/);
  });

  it("reads APP_DOMAIN and INSTANCE_NAME on every call", () => {
    vi.stubEnv("NODE_ENV", "production");
    vi.stubEnv("APP_DOMAIN", "A.Example.com");
    vi.stubEnv("INSTANCE_NAME", "");
    expect(instance()).toEqual({
      name: "modulo",
      appDomain: "a.example.com",
      appHostTemplate: "{app}-app.{zone}",
      githubAppSlug: null,
    });
    vi.stubEnv("APP_DOMAIN", "b.example.com");
    vi.stubEnv("INSTANCE_NAME", "Mine");
    expect(instance().appDomain).toBe("b.example.com");
    expect(instance().name).toBe("Mine");
  });

  it("falls back to example.com outside production (make dev)", () => {
    vi.stubEnv("NODE_ENV", "development");
    vi.stubEnv("APP_DOMAIN", "");
    expect(instance().appDomain).toBe("example.com");
  });

  it("reads APP_HOST_TEMPLATE, defaults it, and refuses a bad one at start-up", () => {
    vi.stubEnv("APP_HOST_TEMPLATE", "");
    expect(instance().appHostTemplate).toBe("{app}-app.{zone}");
    vi.stubEnv("APP_HOST_TEMPLATE", " {app}.{zone} ");
    expect(instance().appHostTemplate).toBe("{app}.{zone}");
    for (const bad of [
      "{app}.apps.{zone}",
      "{app}-app.example.com",
      "{app}{app}.{zone}",
      "app.{zone}",
    ]) {
      vi.stubEnv("APP_HOST_TEMPLATE", bad);
      expect(() => instance(), bad).toThrow(/APP_HOST_TEMPLATE/);
    }
  });

  it("has no install URL without a slug", () => {
    vi.stubEnv("GITHUB_APP_SLUG", "");
    expect(githubAppInstallUrl()).toBeNull();
    vi.stubEnv("GITHUB_APP_SLUG", "x");
    expect(githubAppInstallUrl()).toBe("https://github.com/apps/x/installations/new");
  });
});
