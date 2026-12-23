import { createHmac, randomUUID } from "node:crypto";
import { api } from "@server/app";
import { db, githubDeliveries } from "@server/db";
import { GROUPS, resetRateLimits } from "@server/ratelimit";
import { eq } from "drizzle-orm";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { makeProject, makeUser, request } from "./helpers";

const SECRET = "test-webhook-secret";
const sign = (body: string, secret = SECRET) =>
  `sha256=${createHmac("sha256", secret).update(body).digest("hex")}`;
const peer = (addr: string) => ({ incoming: { socket: { remoteAddress: addr } } });

function deliver(opts: { good?: boolean; from?: string } = {}) {
  // A unique body each time: identical push bodies are deduplicated.
  const body = JSON.stringify({ zen: "hi", n: randomUUID() });
  const id = randomUUID();
  return {
    id,
    res: () =>
      api.request(
        "/api/github/webhook",
        {
          method: "POST",
          body,
          headers: {
            "x-hub-signature-256": sign(body, opts.good === false ? "wrong" : SECRET),
            "x-github-delivery": id,
            "x-github-event": "push",
          },
        },
        peer(opts.from ?? "203.0.113.20"),
      ),
  };
}

beforeEach(() => {
  resetRateLimits();
  vi.spyOn(console, "log").mockImplementation(() => {});
});
afterEach(() => vi.restoreAllMocks());

describe("webhook limit", () => {
  it("applies after the signature: bad signatures are 401 at any rate and use no quota", async () => {
    for (let i = 0; i < GROUPS.webhook.max + 20; i++) {
      expect((await deliver({ good: false }).res()).status).toBe(401);
    }
    // The quota is untouched: a valid delivery from the same client still goes in.
    const d = deliver();
    expect((await d.res()).status).toBe(202);
  });

  it("a valid delivery over the limit is a 429 with Retry-After, logged by id, never stored", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    for (let i = 0; i < GROUPS.webhook.max; i++) {
      expect([200, 202]).toContain((await deliver().res()).status);
    }
    const over = deliver();
    const res = await over.res();
    expect(res.status).toBe(429);
    expect(Number(res.headers.get("Retry-After"))).toBeGreaterThanOrEqual(1);
    expect(await res.json()).toEqual({ error: "rate_limited" });
    expect(
      await db().select().from(githubDeliveries).where(eq(githubDeliveries.deliveryId, over.id)),
    ).toHaveLength(0);
    const line = String(warn.mock.calls.at(-1)?.[0]);
    expect(line).toContain(`delivery=${over.id}`);
    expect(line).toContain("event=push");
    expect(line).not.toContain("zen");
    // Once limited, a bad signature is still a 401, not a 429.
    expect((await deliver({ good: false }).res()).status).toBe(401);
    // A redelivery after the window works: simulated by clearing the store.
    resetRateLimits();
    expect((await over.res()).status).toBe(202);
  }, 60_000);
});

describe("route groups on the real routes", () => {
  it("sign-in: the 21st request from one peer is a 429; a spoofed header changes nothing", async () => {
    let last = 0;
    for (let i = 0; i < GROUPS.auth.max + 1; i++) {
      last = (
        await api.request(
          "/api/auth/get-session",
          { headers: { "cf-connecting-ip": `198.51.100.${i + 1}` } },
          peer("203.0.113.30"),
        )
      ).status;
    }
    expect(last).toBe(429);
  });

  it("envwrite: 429 after 30 writes by one user, not for another user", async () => {
    const dev = await makeUser();
    const other = await makeUser();
    const project = await makeProject([
      [dev, "developer"],
      [other, "developer"],
    ]);
    const path = `/api/projects/${project.slug}/env/NOPE`;
    for (let i = 0; i < GROUPS.envwrite.max; i++) {
      expect((await request(dev, "DELETE", path)).status).not.toBe(429);
    }
    const over = await request(dev, "DELETE", path);
    expect(over.status).toBe(429);
    expect(over.json).toEqual({ error: "rate_limited" });
    expect((await request(other, "DELETE", path)).status).not.toBe(429);
  });

  it("the permission answer still comes first: a viewer is 403, never 429", async () => {
    const viewer = await makeUser();
    const project = await makeProject([[viewer, "viewer"]]);
    for (let i = 0; i < GROUPS.envwrite.max + 10; i++) {
      expect(
        (await request(viewer, "DELETE", `/api/projects/${project.slug}/env/NOPE`)).status,
      ).toBe(403);
    }
  });

  it("write (default): any other write is a 429 after 120 a minute", async () => {
    const u = await makeUser();
    for (let i = 0; i < GROUPS.write.max; i++) {
      expect((await request(u, "POST", "/api/nothing-here", {})).status).not.toBe(429);
    }
    expect((await request(u, "POST", "/api/nothing-here", {})).status).toBe(429);
    // Reads are not counted.
    expect((await request(u, "GET", "/api/me")).status).toBe(200);
  }, 60_000);
});
