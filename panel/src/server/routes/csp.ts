import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import { limit } from "../ratelimit";

// Receives Content-Security-Policy violation reports from browsers.
//
// No session: browsers may send reports without cookies. It is exempt from the
// cross-site guard (csrf.ts) because the report POST does not always carry an
// Origin or Sec-Fetch-Site: same-origin. That is safe because the only effect
// of a request here is at most 20 log lines a minute, and the reply never
// contains anything from the request. Per client address: 30 a minute (429 over).
//
// Logged: the violated directive, the blocked URI (origin and path only, no
// query or fragment, cut to 100 characters) and the document path. Never the
// body, never a script sample, never a query string.

const MAX_BODY = 4 * 1024;
const MAX_LOGS_PER_MINUTE = 20;
const LEGACY = "application/csp-report";
const MODERN = "application/reports+json";

// Legacy (report-uri): {"csp-report": {...}}. Modern (report-to): an array.
const legacySchema = z.object({
  "csp-report": z.object({
    "violated-directive": z.string().optional(),
    "effective-directive": z.string().optional(),
    "blocked-uri": z.string().optional(),
    "document-uri": z.string().optional(),
  }),
});
const modernSchema = z.array(
  z.object({
    type: z.string(),
    body: z.object({
      effectiveDirective: z.string().optional(),
      violatedDirective: z.string().optional(),
      blockedURL: z.string().optional(),
      documentURL: z.string().optional(),
    }),
  }),
);

export type Violation = { directive: string; blocked: string; path: string };

const printable = (s: string) => s.replace(/[^\x20-\x7e]/g, "?");
const cut = (s: string, n: number) => (s.length > n ? `${s.slice(0, n)}...` : s);

export function cleanDirective(raw: string | undefined): string {
  const first = (raw ?? "").trim().split(/\s+/)[0] ?? "";
  return /^[a-z-]{1,40}$/.test(first) ? first : "unknown";
}

// The blocked URI is a URL, or a keyword such as "inline", "eval" or "data".
export function cleanBlocked(raw: string | undefined): string {
  const s = (raw ?? "").trim();
  if (!s) return "unknown";
  if (/^[a-z-]{1,20}$/.test(s)) return s;
  try {
    const u = new URL(s);
    if (u.protocol === "http:" || u.protocol === "https:") {
      return printable(cut(`${u.origin}${u.pathname}`, 100));
    }
    return `${u.protocol.replace(/[^a-z]/g, "")}:`;
  } catch {
    return "unparsable";
  }
}

export function cleanPath(raw: string | undefined): string {
  if (!raw) return "unknown";
  try {
    return printable(cut(new URL(raw).pathname, 100));
  } catch {
    return "unparsable";
  }
}

export function violationsFrom(json: unknown): Violation[] {
  const legacy = legacySchema.safeParse(json);
  if (legacy.success) {
    const r = legacy.data["csp-report"];
    return [
      {
        directive: cleanDirective(r["effective-directive"] ?? r["violated-directive"]),
        blocked: cleanBlocked(r["blocked-uri"]),
        path: cleanPath(r["document-uri"]),
      },
    ];
  }
  const modern = modernSchema.safeParse(json);
  if (modern.success) {
    return modern.data
      .filter((e) => e.type === "csp-violation")
      .slice(0, MAX_LOGS_PER_MINUTE)
      .map((e) => ({
        directive: cleanDirective(e.body.effectiveDirective ?? e.body.violatedDirective),
        blocked: cleanBlocked(e.body.blockedURL),
        path: cleanPath(e.body.documentURL),
      }));
  }
  return [];
}

// At most `max` log lines in any `windowMs`, for the whole process.
export function logBudget(max = MAX_LOGS_PER_MINUTE, windowMs = 60_000) {
  let times: number[] = [];
  return {
    take(now = Date.now()): boolean {
      times = times.filter((t) => now - t < windowMs);
      if (times.length >= max) return false;
      times.push(now);
      return true;
    },
    reset() {
      times = [];
    },
  };
}

export const budget = logBudget();

const tooBig = bodyLimit({
  maxSize: MAX_BODY,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

export const cspRoutes = new Hono().post(
  "/csp-report",
  limit("csp-report", "ip"),
  tooBig,
  async (c) => {
    const type = (c.req.header("content-type") ?? "").split(";")[0]?.trim().toLowerCase();
    if (type !== LEGACY && type !== MODERN) {
      return c.json({ error: "unsupported_media_type" as const }, 415);
    }
    let json: unknown;
    try {
      json = JSON.parse(await c.req.text());
    } catch {
      return c.json({ error: "bad_report" as const }, 400);
    }
    const found = violationsFrom(json);
    if (found.length === 0) return c.json({ error: "bad_report" as const }, 400);
    for (const v of found) {
      if (!budget.take()) break;
      console.warn(`csp-violation directive=${v.directive} blocked=${v.blocked} path=${v.path}`);
    }
    return c.body(null, 204);
  },
);
