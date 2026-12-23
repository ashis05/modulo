import { api } from "@server/app";
import { clientIp, parseTrustedProxies } from "@server/clientip";
import {
  consume,
  GROUPS,
  type GroupName,
  limit,
  MAX_KEYS,
  resetRateLimits,
  storeSize,
} from "@server/ratelimit";
import { Hono } from "hono";
import { beforeEach, describe, expect, it } from "vitest";

beforeEach(resetRateLimits);

describe("the shared limiter", () => {
  it("lets `max` through, then answers with the seconds to wait", () => {
    const now = 1_000_000;
    for (let i = 0; i < GROUPS.logsearch.max; i++) {
      expect(consume("logsearch", "user:a", now + i)).toBeNull();
    }
    const wait = consume("logsearch", "user:a", now + 1000);
    expect(wait).toBeGreaterThanOrEqual(1);
    expect(wait).toBeLessThanOrEqual(60);
  });

  it("slides: the window frees a slot when the oldest hit is old enough", () => {
    const g = GROUPS.logsearch;
    for (let i = 0; i < g.max; i++) consume("logsearch", "user:a", 0);
    expect(consume("logsearch", "user:a", g.windowMs - 1)).not.toBeNull();
    expect(consume("logsearch", "user:a", g.windowMs)).toBeNull();
  });

  it("keeps users, IPs and groups apart", () => {
    for (let i = 0; i < GROUPS.logsearch.max; i++) consume("logsearch", "user:a");
    expect(consume("logsearch", "user:a")).not.toBeNull();
    expect(consume("logsearch", "user:b")).toBeNull();
    expect(consume("logtail", "user:a")).toBeNull();
    for (let i = 0; i < GROUPS.auth.max; i++) consume("auth", "ip:1.1.1.1");
    expect(consume("auth", "ip:1.1.1.1")).not.toBeNull();
    expect(consume("auth", "ip:2.2.2.2")).toBeNull();
  });

  it("cannot grow without bound under a flood of random IPs", () => {
    const now = Date.now();
    for (let i = 0; i < MAX_KEYS * 3; i++) {
      consume("auth", `ip:10.${(i >> 16) & 255}.${(i >> 8) & 255}.${i & 255}`, now);
    }
    expect(storeSize()).toBeLessThanOrEqual(MAX_KEYS + 1);
    // Still working afterwards, and a fresh key is not blocked.
    expect(consume("auth", "ip:9.9.9.9", now)).toBeNull();
  });

  it("every group has a positive limit and a window of at least a minute", () => {
    for (const g of Object.values(GROUPS)) {
      expect(g.max).toBeGreaterThan(0);
      expect(g.windowMs).toBeGreaterThanOrEqual(60_000);
    }
  });
});

// A tiny app that fakes the session, so each group is tested through the real
// middleware: the (limit + 1)th request is a 429 with Retry-After and the
// documented body.
function appFor(group: GroupName, kind: "user" | "ip" | "project") {
  return new Hono()
    .use(async (c, next) => {
      c.set("user" as never, { id: c.req.header("x-user") ?? "u1" } as never);
      c.set("project" as never, { id: c.req.header("x-project") ?? "p1" } as never);
      c.set("clientIp" as never, (c.req.header("x-ip") ?? "1.1.1.1") as never);
      await next();
    })
    .get("/x", limit(group, kind), (c) => c.text("ok"));
}

const KIND: Record<GroupName, "user" | "ip" | "project"> = {
  auth: "ip",
  webhook: "ip",
  "csp-report": "ip",
  logsearch: "user",
  logtail: "user",
  dbread: "user",
  dbwrite: "user",
  cratebrowse: "user",
  build: "user",
  "build-cancel": "user",
  "build-project": "project",
  envwrite: "user",
  instance: "user",
  write: "user",
  "access-login": "user",
  "access-window": "user",
  "backup-write": "user",
  "backup-test": "user",
  "backup-run": "project",
  restore: "project",
  dump: "user",
  "dump-project": "project",
  "dump-file": "user",
  relread: "user",
};

describe("limit() per group", () => {
  for (const name of Object.keys(GROUPS) as GroupName[]) {
    it(`${name}: request ${GROUPS[name].max + 1} is a 429`, async () => {
      const app = appFor(name, KIND[name]);
      for (let i = 0; i < GROUPS[name].max; i++) {
        expect((await app.request("/x")).status).toBe(200);
      }
      const res = await app.request("/x");
      expect(res.status).toBe(429);
      expect(await res.json()).toEqual({ error: "rate_limited" });
      expect(Number(res.headers.get("Retry-After"))).toBeGreaterThanOrEqual(1);
      // Someone else is not affected.
      const other = await app.request("/x", {
        headers: { "x-user": "u2", "x-project": "p2", "x-ip": "2.2.2.2" },
      });
      expect(other.status).toBe(200);
    });
  }
});

describe("the sign-in group through the real app", () => {
  const peer = (addr: string) => ({ incoming: { socket: { remoteAddress: addr } } });

  it("429s the request after the limit from one peer, and only that peer", async () => {
    let last = 0;
    for (let i = 0; i < GROUPS.auth.max + 1; i++) {
      last = (await api.request("/api/auth/ok", {}, peer("203.0.113.9"))).status;
      if (i < GROUPS.auth.max) expect(last).not.toBe(429);
    }
    expect(last).toBe(429);
    expect((await api.request("/api/auth/ok", {}, peer("203.0.113.10"))).status).not.toBe(429);
  });

  it("spoofing: a fresh CF-Connecting-IP per request from an untrusted peer is still one client", async () => {
    let last = 0;
    for (let i = 0; i < GROUPS.auth.max + 1; i++) {
      const res = await api.request(
        "/api/auth/ok",
        { headers: { "cf-connecting-ip": `198.51.100.${i + 1}`, "x-forwarded-for": `9.9.9.${i}` } },
        peer("203.0.113.50"),
      );
      last = res.status;
    }
    expect(last).toBe(429);
  });

  it("a header cannot pick someone else's bucket either", async () => {
    // The victim's address is 198.51.100.77. The attacker (untrusted peer) names it.
    for (let i = 0; i < GROUPS.auth.max + 1; i++) {
      await api.request(
        "/api/auth/ok",
        { headers: { "cf-connecting-ip": "198.51.100.77" } },
        peer("203.0.113.51"),
      );
    }
    const victim = await api.request("/api/auth/ok", {}, peer("198.51.100.77"));
    expect(victim.status).not.toBe(429);
  });
});

describe("a trusted peer: one bucket per real client", () => {
  it("keys on CF-Connecting-IP only when the peer is trusted", async () => {
    const trusted = parseTrustedProxies("172.30.0.0/16");
    const app = new Hono()
      .use(clientIp(() => trusted))
      .get("/x", limit("auth", "ip"), (c) => c.text("ok"));
    const via = (peer: string, ip: string) =>
      app.request(
        "/x",
        { headers: { "cf-connecting-ip": ip } },
        { incoming: { socket: { remoteAddress: peer } } },
      );
    for (let i = 0; i < GROUPS.auth.max; i++) await via("172.30.0.3", "198.51.100.1");
    expect((await via("172.30.0.3", "198.51.100.1")).status).toBe(429);
    expect((await via("172.30.0.3", "198.51.100.2")).status).toBe(200);
  });
});
