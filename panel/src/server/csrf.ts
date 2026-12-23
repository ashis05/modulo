import { createMiddleware } from "hono/factory";
import { config } from "./config";

// Cross-site request guard for every state-changing request under /api.
//
// Apps live at <app>.example.com, which is *same-site* with the panel, so a
// SameSite=Lax session cookie is sent when an app's page posts to the panel.
// Several routes take no body (restart, rotate-password, redeploy, cancel), so
// nothing else would stop that. A browser always sends Origin on a cross-origin
// POST/PUT/PATCH/DELETE: it must be exactly the panel's own origin. When Origin
// is absent, Sec-Fetch-Site must say "same-origin" ("same-site" is refused).
//
// Exempt: the GitHub webhook (authenticated by its HMAC, sent by GitHub, not a
// browser), and the CSP report endpoint (browsers do not always send Origin or
// Sec-Fetch-Site on a report, and that route has no effect beyond a rate-limited
// log line; see routes/csp.ts). Reads (GET, HEAD, OPTIONS) change nothing and are not checked.
const SAFE = new Set(["GET", "HEAD", "OPTIONS"]);
const EXEMPT = /^\/api\/(github\/webhook|csp-report)$/;

export function sameOrigin(
  method: string,
  path: string,
  origin: string | undefined,
  fetchSite: string | undefined,
  panelOrigin: string,
): boolean {
  if (SAFE.has(method.toUpperCase()) || EXEMPT.test(path)) return true;
  if (origin !== undefined) return origin === panelOrigin;
  return fetchSite === "same-origin";
}

export const csrfGuard = createMiddleware(async (c, next) => {
  if (SAFE.has(c.req.method.toUpperCase()) || EXEMPT.test(c.req.path)) return next();
  const panelOrigin = new URL(config().authUrl).origin;
  const ok = sameOrigin(
    c.req.method,
    c.req.path,
    c.req.header("origin"),
    c.req.header("sec-fetch-site"),
    panelOrigin,
  );
  if (!ok) return c.json({ error: "forbidden" as const, reason: "cross_site" as const }, 403);
  return next();
});
