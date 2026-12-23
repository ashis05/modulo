import { and, desc, eq, gt, sql } from "drizzle-orm";
import { z } from "zod";
import { db, sessions } from "./db";

// Session lifetimes. Better Auth's own defaults are the same
// numbers, but we set them explicitly so a library update cannot change them.
export const SESSION_TTL = {
  expiresInSeconds: 7 * 24 * 3600, // each use pushes the expiry 7 days out...
  updateAgeSeconds: 24 * 3600, // ...at most once a day
} as const;

// Absolute cap: however active, a session dies this long after it was created.
// Better Auth keeps extending a session on use, so it needs this on top.
export const SESSION_MAX_AGE_DAYS = 30;
export const SESSION_MAX_AGE_MS = SESSION_MAX_AGE_DAYS * 24 * 3600 * 1000;

// Sessions created at or before this are over the cap. One definition for the
// gate and the SSE re-check, so they cannot drift.
export function capCutoff(now = Date.now()): Date {
  return new Date(now - SESSION_MAX_AGE_MS);
}

export function overCap(createdAt: Date, now = Date.now()): boolean {
  return createdAt.getTime() <= capCutoff(now).getTime();
}

// Deletes the row when it is over the cap. True when it was.
export async function enforceCap(sessionId: string, createdAt: Date): Promise<boolean> {
  if (!overCap(createdAt)) return false;
  await db().delete(sessions).where(eq(sessions.id, sessionId));
  return true;
}

// ---- what the lists return ---------------------------------------------------

// Explicit columns: `token` is never selected for a list.
const LIST_COLUMNS = {
  id: sessions.id,
  createdAt: sessions.createdAt,
  updatedAt: sessions.updatedAt,
  expiresAt: sessions.expiresAt,
  ipAddress: sessions.ipAddress,
  userAgent: sessions.userAgent,
} as const;

export const sessionView = z.object({
  id: z.uuid(),
  createdAt: z.string(),
  lastRefreshedAt: z.string(), // updated_at: refreshed at most once a day, so coarse
  expiresAt: z.string(),
  ip: z.string().nullable(),
  browser: z.string(),
  current: z.boolean(),
});
export const sessionList = z.object({ sessions: z.array(sessionView) });
export type SessionView = z.infer<typeof sessionView>;

// A short, readable "Firefox on Linux". Not a full parser: it covers who uses
// this panel; anything else is "Unknown browser".
export function describeAgent(ua: string | null | undefined): string {
  if (!ua) return "Unknown browser";
  const browser = /Edg(e|A|iOS)?\//.test(ua)
    ? "Edge"
    : /OPR\/|Opera/.test(ua)
      ? "Opera"
      : /Firefox\/|FxiOS\//.test(ua)
        ? "Firefox"
        : /Chrome\/|CriOS\//.test(ua)
          ? "Chrome"
          : /Safari\//.test(ua)
            ? "Safari"
            : /^curl\//.test(ua)
              ? "curl"
              : null;
  const os = /Android/.test(ua)
    ? "Android"
    : /iPhone|iPad|iPod/.test(ua)
      ? "iOS"
      : /Windows/.test(ua)
        ? "Windows"
        : /Mac OS X|Macintosh/.test(ua)
          ? "macOS"
          : /CrOS/.test(ua)
            ? "ChromeOS"
            : /Linux|X11/.test(ua)
              ? "Linux"
              : null;
  if (browser && os) return `${browser} on ${os}`;
  return browser ?? os ?? "Unknown browser";
}

// Live sessions of one user (not expired, not over the cap), newest first.
export async function listSessions(userId: string, currentId: string | null) {
  const rows = await db()
    .select(LIST_COLUMNS)
    .from(sessions)
    .where(
      and(
        eq(sessions.userId, userId),
        gt(sessions.expiresAt, sql`now()`),
        gt(sessions.createdAt, capCutoff()),
      ),
    )
    .orderBy(desc(sessions.createdAt));
  return sessionList.parse({
    sessions: rows.map((r) => ({
      id: r.id,
      createdAt: r.createdAt.toISOString(),
      lastRefreshedAt: r.updatedAt.toISOString(),
      expiresAt: r.expiresAt.toISOString(),
      ip: r.ipAddress,
      browser: describeAgent(r.userAgent),
      current: r.id === currentId,
    })),
  });
}
