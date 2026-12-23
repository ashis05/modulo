import type { MiddlewareHandler } from "hono";

// Security headers for every response the panel sends: the SPA, its assets,
// the API and 404s. Traefik keeps its three older ones (frame deny, nosniff,
// referrer policy; deploy/traefik/dynamic/panel.yml). Everything here is new
// and set only here, so no header is sent twice with different values.
//
// The policy comes from the inventory of the production build:
//  - one module script and one stylesheet, both from /assets, no inline script;
//  - libsodium (sealed boxes for database credentials) compiles WebAssembly,
//    which needs 'wasm-unsafe-eval'. That is NOT 'unsafe-eval': it allows
//    WebAssembly compilation only, not eval() or new Function();
//  - react-style-singleton (pulled in by Radix dialogs) adds a <style> element
//    at runtime, so style-src-elem needs 'unsafe-inline'. Style attributes
//    stay blocked: React and floating UI set styles through the CSSOM, which
//    CSP does not restrict;
//  - fonts are served by the panel; no data: URLs, no frames, no
//    workers, no third-party hosts. The GitHub sign-in is a fetch to our own
//    API followed by a full-page navigation, which CSP does not restrict.
export const CSP_REPORT_PATH = "/api/csp-report";

const DIRECTIVES: readonly (readonly [string, string])[] = [
  ["default-src", "'none'"],
  ["script-src", "'self' 'wasm-unsafe-eval' https://static.cloudflareinsights.com"],
  ["style-src", "'self'"],
  ["style-src-elem", "'self' 'unsafe-inline'"],
  ["font-src", "'self'"],
  ["img-src", "'self' https://avatars.githubusercontent.com"],
  ["connect-src", "'self' https://cloudflareinsights.com"],
  ["manifest-src", "'self'"],
  ["base-uri", "'none'"],
  ["form-action", "'self'"],
  ["frame-ancestors", "'none'"],
  ["object-src", "'none'"],
  ["report-uri", CSP_REPORT_PATH],
  ["report-to", "csp"],
];

export const CSP = DIRECTIVES.map(([k, v]) => `${k} ${v}`).join("; ");

// The crate file browser talks to the S3 host straight from the browser, with
// presigned URLs (a PUT of each upload part, a GET for a preview image or text). That one
// origin, and only for those two directives, is added when the domain is known. Nothing
// else changes, and frames stay forbidden.
export function s3Origin(env: NodeJS.ProcessEnv = process.env): string | null {
  const domain = (env.APP_DOMAIN ?? "").trim().toLowerCase();
  return /^[a-z0-9.-]+$/.test(domain) ? `https://s3.${domain}` : null;
}

export function cspWithS3(origin: string | null): string {
  if (!origin) return CSP;
  return DIRECTIVES.map(([k, v]) => {
    return k === "img-src" || k === "connect-src" ? `${k} ${v} ${origin}` : `${k} ${v}`;
  }).join("; ");
}

// Every powerful browser feature switched off. The panel uses none of them.
const OFF = [
  "accelerometer",
  "autoplay",
  "bluetooth",
  "camera",
  "clipboard-read",
  "display-capture",
  "encrypted-media",
  "fullscreen",
  "geolocation",
  "gyroscope",
  "hid",
  "idle-detection",
  "magnetometer",
  "microphone",
  "midi",
  "payment",
  "picture-in-picture",
  "publickey-credentials-get",
  "screen-wake-lock",
  "serial",
  "usb",
  "xr-spatial-tracking",
];
// clipboard-write stays for the copy buttons (own origin only).
export const PERMISSIONS_POLICY = [...OFF.map((f) => `${f}=()`), "clipboard-write=(self)"].join(
  ", ",
);

// CSP_ENFORCE=1 sends the policy as Content-Security-Policy. Anything else
// sends it as Content-Security-Policy-Report-Only (violations are reported but
// nothing is blocked), so turning enforcement on is a .env change.
export function enforcing(env: NodeJS.ProcessEnv = process.env): boolean {
  return env.CSP_ENFORCE === "1";
}

export function securityHeaderValues(
  enforce: boolean,
  s3: string | null = null,
): Record<string, string> {
  return {
    [enforce ? "Content-Security-Policy" : "Content-Security-Policy-Report-Only"]: cspWithS3(s3),
    "Reporting-Endpoints": `csp="${CSP_REPORT_PATH}"`,
    "Permissions-Policy": PERMISSIONS_POLICY,
    "Cross-Origin-Opener-Policy": "same-origin",
    "Cross-Origin-Resource-Policy": "same-origin",
  };
}

export const securityHeaders: MiddlewareHandler = async (c, next) => {
  await next();
  const values = securityHeaderValues(enforcing(), s3Origin());
  try {
    for (const [k, v] of Object.entries(values)) c.res.headers.set(k, v);
  } catch {
    // An immutable response (some static-file responses): copy it, then set.
    c.res = new Response(c.res.body, c.res);
    for (const [k, v] of Object.entries(values)) c.res.headers.set(k, v);
  }
};
