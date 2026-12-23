import { BlockList, isIP } from "node:net";
import { getConnInfo } from "@hono/node-server/conninfo";
import type { Context, MiddlewareHandler } from "hono";

// The client address that rate limits (and session rows) are keyed on.
//
// Behind Cloudflare every request reaches the panel from Traefik, so the TCP
// peer says nothing about the person. Cloudflare puts the real address in
// CF-Connecting-IP, and that header is only believable when the peer is one of
// OUR proxies (TRUSTED_PROXIES: the Traefik container's network). From any other
// peer the header is ignored and the peer itself is the key. X-Forwarded-For is
// never read here. Traefik only serves the panel host to cloudflared (see
// deploy/traefik/dynamic/panel.yml), so apps and connectors cannot get a forged
// header past Traefik in the first place; this check is the second layer.

export const CLIENT_IP_HEADER = "x-modulo-client-ip";
// Used only when a request has no socket at all (never in production).
export const NO_PEER = "no-peer";

export type TrustedProxies = { has(ip: string): boolean };

// Parses "172.30.0.0/16, 10.0.0.5". An entry that is not an address or a CIDR
// range throws, so a typo stops the panel at startup instead of silently
// trusting nothing (or, worse, the wrong thing).
export function parseTrustedProxies(value: string | undefined): TrustedProxies {
  const list = new BlockList();
  let any = false;
  for (const raw of (value ?? "").split(",")) {
    const entry = raw.trim();
    if (!entry) continue;
    const [addr = "", prefix, extra] = entry.split("/");
    const family = isIP(addr);
    const bits = prefix === undefined ? undefined : Number(prefix);
    const max = family === 4 ? 32 : 128;
    if (
      !family ||
      extra !== undefined ||
      (prefix !== undefined && !(/^\d{1,3}$/.test(prefix) && (bits ?? 999) <= max))
    ) {
      throw new Error(`TRUSTED_PROXIES: "${entry}" is not an IP address or CIDR range`);
    }
    const fam = family === 4 ? "ipv4" : "ipv6";
    if (bits === undefined) list.addAddress(addr, fam);
    else list.addSubnet(addr, bits, fam);
    any = true;
  }
  return { has: (ip) => any && inList(list, ip) };
}

// TRUSTED_PROXIES from the environment, parsed once per value. Read directly
// (not through config()) so the limiter works in unit tests with no secrets set.
let envCache: { raw: string; parsed: TrustedProxies } | undefined;
export function trustedFromEnv(): TrustedProxies {
  const raw = process.env.TRUSTED_PROXIES ?? "";
  if (envCache?.raw !== raw) envCache = { raw, parsed: parseTrustedProxies(raw) };
  return envCache.parsed;
}

function inList(list: BlockList, ip: string): boolean {
  const v4 = fromMapped(ip);
  if (v4) return list.check(v4, "ipv4");
  const family = isIP(ip);
  return family === 0 ? false : list.check(ip, family === 4 ? "ipv4" : "ipv6");
}

// "::ffff:1.2.3.4" is the IPv4 address 1.2.3.4 (Node reports peers this way on
// a dual-stack socket).
function fromMapped(ip: string): string | null {
  const m = /^::ffff:(\d{1,3}(?:\.\d{1,3}){3})$/i.exec(ip);
  return m?.[1] && isIP(m[1]) === 4 ? m[1] : null;
}

function expandV6(input: string): number[] {
  let s = input.toLowerCase();
  const zone = s.indexOf("%");
  if (zone >= 0) s = s.slice(0, zone);
  // A dotted tail (::1.2.3.4) becomes two groups.
  const dotted = /(\d{1,3}(?:\.\d{1,3}){3})$/.exec(s);
  if (dotted?.[1]) {
    const [a = 0, b = 0, c = 0, d = 0] = dotted[1].split(".").map(Number);
    s = `${s.slice(0, -dotted[1].length)}${((a << 8) | b).toString(16)}:${((c << 8) | d).toString(16)}`;
  }
  const [head = "", tail, ...rest] = s.split("::");
  if (rest.length > 0) return [];
  const left = head ? head.split(":") : [];
  const right = tail ? tail.split(":") : [];
  const fill = tail === undefined ? 0 : 8 - left.length - right.length;
  const groups = [...left, ...Array<string>(Math.max(0, fill)).fill("0"), ...right];
  return groups.map((g) => Number.parseInt(g, 16));
}

// The key one client is counted under: an IPv4 address as it is, an IPv6
// address as its /64 (a single home gets a whole /64, so rotating inside it
// must not buy a fresh bucket), written "aaaa:bbbb:cccc:dddd::/64". Returns
// null when it is not an IP address.
export function normalizeIp(raw: string): string | null {
  const ip = raw.trim();
  if (!ip || ip.length > 64) return null;
  const family = isIP(ip);
  if (family === 0) return null;
  if (family === 4) return ip;
  const v4 = fromMapped(ip);
  if (v4) return v4;
  const groups = expandV6(ip);
  if (groups.length !== 8 || groups.some((g) => !Number.isFinite(g))) return null;
  const head = groups
    .slice(0, 4)
    .map((g) => g.toString(16).padStart(4, "0"))
    .join(":");
  return `${head}::/64`;
}

// Pure core: the peer address, the header value, and who we trust.
export function resolveClientIp(
  peer: string | undefined,
  header: string | undefined,
  trusted: TrustedProxies,
): string {
  const peerKey = (peer && normalizeIp(peer)) || NO_PEER;
  if (!peer || !trusted.has(peer)) return peerKey;
  // A single plain address only. A list ("a, b") or junk falls back to the peer.
  if (!header || header.includes(",")) return peerKey;
  return normalizeIp(header) ?? peerKey;
}

export function peerAddress(c: Context): string | undefined {
  try {
    return getConnInfo(c).remote.address;
  } catch {
    return undefined; // no socket (tests calling api.request without an env)
  }
}

export function clientIpOf(c: Context, trusted: TrustedProxies): string {
  return resolveClientIp(peerAddress(c), c.req.header("cf-connecting-ip"), trusted);
}

// Early middleware: works the address out once. Handlers read c.get("clientIp").
// Better Auth gets it through withClientIpHeader() below.
export const clientIp =
  (trusted: () => TrustedProxies): MiddlewareHandler =>
  async (c, next) => {
    c.set("clientIp", clientIpOf(c, trusted()));
    await next();
  };

// A copy of the request whose internal client-IP header is OURS: whatever the
// caller sent under that name is dropped first, then the computed address is
// set (an IPv6 key without its "/64", which Better Auth reads as a plain
// address and masks itself). Better Auth is told to read only this header
// (advanced.ipAddress.ipAddressHeaders), so a session row's ip_address and its
// own sign-in limiter are per client, not one shared bucket for cloudflared.
export function withClientIpHeader(req: Request, key: string): Request {
  const headers = new Headers(req.headers);
  headers.delete(CLIENT_IP_HEADER);
  if (key !== NO_PEER) headers.set(CLIENT_IP_HEADER, key.replace(/\/64$/, ""));
  return new Request(req, { headers });
}
