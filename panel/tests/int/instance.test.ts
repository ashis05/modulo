import { afterEach, describe, expect, it, vi } from "vitest";
import { makeUser, request } from "./helpers";

afterEach(() => vi.unstubAllEnvs());

describe("GET /api/instance", () => {
  it("needs a session", async () => {
    expect((await request(null, "GET", "/api/instance")).status).toBe(401);
  });

  it("returns the name, app domain and GitHub App link from the environment", async () => {
    const u = await makeUser();
    vi.stubEnv("INSTANCE_NAME", "Home lab");
    vi.stubEnv("APP_DOMAIN", "apps.example.org");
    vi.stubEnv("GITHUB_APP_SLUG", "my-app");
    const a = await request(u, "GET", "/api/instance");
    expect(a.status).toBe(200);
    expect(a.json).toEqual({
      name: "Home lab",
      appDomain: "apps.example.org",
      appHostTemplate: "{app}-app.{zone}",
      githubAppInstallUrl: "https://github.com/apps/my-app/installations/new",
    });

    // Changed at runtime: no rebuild, no restart.
    vi.stubEnv("INSTANCE_NAME", "Second");
    vi.stubEnv("APP_DOMAIN", "other.example.net");
    vi.stubEnv("GITHUB_APP_SLUG", "");
    vi.stubEnv("APP_HOST_TEMPLATE", "{app}.{zone}");
    const b = await request(u, "GET", "/api/instance");
    expect(b.json).toEqual({
      name: "Second",
      appDomain: "other.example.net",
      appHostTemplate: "{app}.{zone}",
      githubAppInstallUrl: null,
    });
  });

  it("defaults the name to modulo", async () => {
    const u = await makeUser();
    vi.stubEnv("INSTANCE_NAME", "");
    expect((await request(u, "GET", "/api/instance")).json.name).toBe("modulo");
  });
});
