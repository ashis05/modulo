import { api } from "@server/app";
import { describe, expect, it } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

const PANEL = process.env.BETTER_AUTH_URL ?? "";

async function post(cookie: string, path: string, headers: Record<string, string>) {
  const res = await api.request(path, { method: "POST", headers: { cookie, ...headers } });
  return {
    status: res.status,
    json: (await res.json().catch(() => ({}))) as Record<string, unknown>,
  };
}

describe("cross-site guard on the real app", () => {
  it("refuses state changes from another origin, no origin, or null; allows the panel's", async () => {
    const owner = await makeUser();
    const p = await makeProject([[owner, "owner"]]);
    const path = `/api/projects/${p.slug}/databases/nope/restart`;
    const cases: Record<string, string>[] = [
      { origin: "https://evil.platform.test" },
      { origin: "null" },
      { "sec-fetch-site": "same-site" },
      {},
    ];
    for (const h of cases) {
      const r = await post(owner.cookie, path, h);
      expect(r.status, JSON.stringify(h)).toBe(403);
      expect(r.json.reason).toBe("cross_site");
    }
    // The panel's own origin reaches the route (404: no such database).
    expect((await post(owner.cookie, path, { origin: PANEL })).status).toBe(404);
    expect((await post(owner.cookie, path, { "sec-fetch-site": "same-origin" })).status).toBe(404);
    // Reads are not checked.
    expect((await request(owner, "GET", `/api/projects/${p.slug}/databases`)).status).toBe(200);
  });

  it("does not block the webhook (its HMAC decides)", async () => {
    const res = await api.request("/api/github/webhook", { method: "POST", body: "{}" });
    expect(res.status).not.toBe(403);
  });
});
