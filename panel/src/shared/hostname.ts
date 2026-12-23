// Custom-domain hostname rules. The same rules are in Go
// (agent/internal/hostname), and both run contracts/testdata/hostnames.json so
// they cannot drift. The database CHECK on domains.hostname is the last line.

export type DomainMode = "saas" | "account";
export type HostnameReason = "invalid" | "base_domain" | "wildcard_not_allowed" | "too_long";

export const MAX_HOSTNAME_LENGTH = 253;

const SYNTAX = /^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
const NUMERIC = /^[0-9.]+$/;
const FORBIDDEN = "/\\?#@:[]";

export type Normalized = { ok: true; value: string } | { ok: false; reason: "invalid" };

// What a user typed to a candidate hostname: trim, lowercase, strip one
// trailing dot. Refuses a URL, a port, a path, an IP, inner whitespace,
// non-ASCII and an empty value.
export function normalize(input: string): Normalized {
  let s = input.trim();
  if (s === "") return { ok: false, reason: "invalid" };
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c > 127 || c <= 32 || c === 127 || FORBIDDEN.includes(s.charAt(i))) {
      return { ok: false, reason: "invalid" };
    }
  }
  s = s.toLowerCase();
  if (s.endsWith(".")) s = s.slice(0, -1);
  if (s === "" || s.endsWith(".") || NUMERIC.test(s)) return { ok: false, reason: "invalid" };
  return { ok: true, value: s };
}

// null means fine. Nothing equal to or under the base domain (APP_DOMAIN) is
// ever a custom domain.
export function validate(
  hostname: string,
  mode: string,
  baseDomain: string,
): HostnameReason | null {
  if (mode !== "saas" && mode !== "account") return "invalid";
  if (hostname.length > MAX_HOSTNAME_LENGTH) return "too_long";
  if (!SYNTAX.test(hostname) || NUMERIC.test(hostname)) return "invalid";
  const bare = hostname.startsWith("*.") ? hostname.slice(2) : hostname;
  const base = baseDomain.toLowerCase().replace(/\.$/, "");
  if (base !== "" && (bare === base || bare.endsWith(`.${base}`))) return "base_domain";
  if (bare !== hostname && mode === "saas") return "wildcard_not_allowed";
  return null;
}

export function isWildcard(hostname: string): boolean {
  return hostname.startsWith("*.");
}

// A heuristic: two labels is a root (apex) domain, three or more a subdomain.
// No public-suffix list, so example.co.uk is judged a subdomain; the UI says so.
export function isApex(hostname: string): boolean {
  return !isWildcard(hostname) && hostname.split(".").length === 2;
}

// ---- App hostnames -----------------------------------------------------------
// The same rules as agent/internal/hostname/apphost.go; both run
// contracts/testdata/apphosts.json. APP_HOST_TEMPLATE says where an app is
// served: {app} is the slug, {zone} is APP_DOMAIN.

export const DEFAULT_APP_HOST_TEMPLATE = "{app}-app.{zone}";
const MAX_SLUG_LENGTH = 40;
const MAX_LABEL_LENGTH = 63;

export type ParsedAppHostTemplate = { prefix: string; tail: string };

// A string says why the template is refused; an object is the parsed template.
// One DNS label under the zone only, so the wildcard DNS record and the
// Universal SSL certificate (*.zone, one level) cover every app.
export function parseAppHostTemplate(t: string): ParsedAppHostTemplate | string {
  const count = (s: string) => t.split(s).length - 1;
  if (count("{app}") !== 1) return "must contain {app} exactly once";
  if (count("{zone}") !== 1) return "must contain {zone} exactly once";
  if (!t.endsWith(".{zone}")) return "must end with .{zone}";
  const label = t.slice(0, -".{zone}".length);
  if (label.includes(".")) {
    return "must keep the app in a single label under the zone (no dot before .{zone})";
  }
  const at = label.indexOf("{app}");
  const prefix = label.slice(0, at);
  const tail = label.slice(at + "{app}".length);
  if (!/^[a-z0-9-]*$/.test(prefix) || !/^[a-z0-9-]*$/.test(tail)) {
    return "may only use a-z, 0-9 and - outside the placeholders";
  }
  if (prefix.startsWith("-") || tail.endsWith("-") || label.includes("--")) {
    return "the label must not start or end with - or contain --";
  }
  if (prefix.length + tail.length + MAX_SLUG_LENGTH > MAX_LABEL_LENGTH) {
    return "is too long: a 40-character app name would exceed 63 characters in the label";
  }
  return { prefix, tail };
}

function mustParse(template: string): ParsedAppHostTemplate {
  const p = parseAppHostTemplate(template || DEFAULT_APP_HOST_TEMPLATE);
  return typeof p === "string"
    ? (parseAppHostTemplate(DEFAULT_APP_HOST_TEMPLATE) as ParsedAppHostTemplate)
    : p;
}

// The address an app is served at. An empty or bad template renders the
// default (the server refuses to start with a bad one).
export function appHostFor(template: string, slug: string, zone: string): string {
  const { prefix, tail } = mustParse(template);
  return `${prefix}${slug}${tail}.${zone}`;
}

// The inverse of appHostFor: the slug whose address is `host`, or null.
export function appSlugFromHost(template: string, host: string, zone: string): string | null {
  const { prefix, tail } = mustParse(template);
  if (!host.endsWith(`.${zone}`)) return null;
  const label = host.slice(0, -(zone.length + 1));
  if (label.includes(".") || !label.startsWith(prefix)) return null;
  const rest = label.slice(prefix.length);
  if (!rest.endsWith(tail)) return null;
  const slug = rest.slice(0, rest.length - tail.length);
  return slug === "" ? null : slug;
}
