import {
  CLIENT_IP_HEADER,
  NO_PEER,
  normalizeIp,
  parseTrustedProxies,
  resolveClientIp,
  withClientIpHeader,
} from "@server/clientip";
import { describe, expect, it } from "vitest";

const trusted = parseTrustedProxies("172.30.0.0/16");
const none = parseTrustedProxies("");

describe("resolveClientIp", () => {
  it("trusted peer plus a good header: the header", () => {
    expect(resolveClientIp("172.30.0.3", "198.51.100.7", trusted)).toBe("198.51.100.7");
  });
  it("untrusted peer plus a header: the header is ignored", () => {
    expect(resolveClientIp("10.200.0.5", "198.51.100.7", trusted)).toBe("10.200.0.5");
  });
  it("empty trust list: never reads the header", () => {
    expect(resolveClientIp("172.30.0.3", "198.51.100.7", none)).toBe("172.30.0.3");
  });
  it("a bad header falls back to the peer, not to a shared key", () => {
    for (const bad of ["not-an-ip", "1.2.3.4, 5.6.7.8", "999.1.1.1", "1.2.3.4/24", "", " "]) {
      expect(resolveClientIp("172.30.0.3", bad, trusted)).toBe("172.30.0.3");
    }
  });
  it("no header: the peer", () => {
    expect(resolveClientIp("172.30.0.3", undefined, trusted)).toBe("172.30.0.3");
  });
  it("an IPv4-mapped peer is matched as IPv4", () => {
    expect(resolveClientIp("::ffff:172.30.0.3", "198.51.100.7", trusted)).toBe("198.51.100.7");
  });
  it("no peer at all: a fixed no-peer key (never in production)", () => {
    expect(resolveClientIp(undefined, "198.51.100.7", trusted)).toBe(NO_PEER);
  });
});

describe("IPv6 keys on the /64", () => {
  it("collapses addresses inside one /64", () => {
    const a = normalizeIp("2001:db8:1:2:aaaa:bbbb:cccc:dddd");
    const b = normalizeIp("2001:DB8:1:2::1");
    expect(a).toBe("2001:0db8:0001:0002::/64");
    expect(b).toBe(a);
  });
  it("keeps different /64s apart", () => {
    expect(normalizeIp("2001:db8:1:3::1")).not.toBe(normalizeIp("2001:db8:1:2::1"));
  });
  it("a mapped IPv4 is the IPv4", () => {
    expect(normalizeIp("::ffff:1.2.3.4")).toBe("1.2.3.4");
  });
  it("a trusted peer's IPv6 header is used", () => {
    expect(resolveClientIp("172.30.0.3", "2001:db8::5", trusted)).toBe("2001:0db8:0000:0000::/64");
  });
});

describe("parseTrustedProxies", () => {
  it("accepts addresses and CIDR lists", () => {
    const t = parseTrustedProxies("10.0.0.5, 172.30.0.0/16 ,fd00::/8");
    expect(t.has("10.0.0.5")).toBe(true);
    expect(t.has("10.0.0.6")).toBe(false);
    expect(t.has("172.30.200.1")).toBe(true);
    expect(t.has("172.27.0.1")).toBe(false);
    expect(t.has("fd12::1")).toBe(true);
  });
  it("rejects a typo loudly", () => {
    for (const bad of ["172.30.0.0/33", "banana", "1.2.3.4/x", "1.2.3.4/16/8"]) {
      expect(() => parseTrustedProxies(bad)).toThrow(/TRUSTED_PROXIES/);
    }
  });
});

describe("the internal header Better Auth reads", () => {
  it("overwrites anything the caller sent", () => {
    const req = new Request("http://x/api/auth/x", {
      headers: { [CLIENT_IP_HEADER]: "6.6.6.6", "x-forwarded-for": "7.7.7.7" },
    });
    const out = withClientIpHeader(req, "198.51.100.7");
    expect(out.headers.get(CLIENT_IP_HEADER)).toBe("198.51.100.7");
  });
  it("is named x-modulo-client-ip", () => {
    expect(CLIENT_IP_HEADER).toBe("x-modulo-client-ip");
  });
  it("is removed when there is no peer, never left as the caller's value", () => {
    const req = new Request("http://x/", { headers: { [CLIENT_IP_HEADER]: "6.6.6.6" } });
    expect(withClientIpHeader(req, NO_PEER).headers.get(CLIENT_IP_HEADER)).toBeNull();
  });
  it("passes an IPv6 /64 key as a plain address", () => {
    const req = new Request("http://x/");
    expect(withClientIpHeader(req, "2001:0db8:0000:0000::/64").headers.get(CLIENT_IP_HEADER)).toBe(
      "2001:0db8:0000:0000::",
    );
  });
  it("keeps the method and body of a POST", async () => {
    const req = new Request("http://x/", { method: "POST", body: "hello" });
    const out = withClientIpHeader(req, "1.2.3.4");
    expect(out.method).toBe("POST");
    expect(await out.text()).toBe("hello");
  });
});
