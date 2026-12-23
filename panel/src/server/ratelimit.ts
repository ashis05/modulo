import type { Context, MiddlewareHandler } from "hono";
import type { Env } from "./middleware";

// One shared rate limiter. A sliding window in memory: one panel process, and a
// restart only forgives, never blocks (the safe direction for a lockout). Every
// limit lives in GROUPS below; a route names its group and its key kind.
//
// "user" limits run AFTER requireCan(), so a stranger still gets the permission
// answer first. "ip" limits use the client address from clientip.ts.

export type Group = { max: number; windowMs: number };

const MIN = 60_000;
const HOUR = 3_600_000;

// Group name -> limit. Change numbers here and nowhere else.
export const GROUPS = {
  auth: { max: 20, windowMs: MIN }, // /api/auth/*, per IP
  webhook: { max: 300, windowMs: MIN }, // POST /api/github/webhook, per IP, after the HMAC
  "csp-report": { max: 30, windowMs: MIN }, // per IP
  logsearch: { max: 20, windowMs: MIN }, // log history search starts, per user
  logtail: { max: 20, windowMs: MIN }, // live tail starts, per user
  dbread: { max: 60, windowMs: MIN }, // SQL console and table browser reads, per user
  dbwrite: { max: 20, windowMs: MIN }, // SQL console and table browser writes, per user
  cratebrowse: { max: 120, windowMs: MIN }, // crate file browser requests (list, presign, delete), per user
  build: { max: 10, windowMs: MIN }, // build, redeploy, rollback, per user
  "build-project": { max: 30, windowMs: HOUR }, // the same triggers, per project
  "build-cancel": { max: 30, windowMs: MIN }, // stopping a build, per user
  envwrite: { max: 30, windowMs: MIN }, // env writes and deletes, per user
  instance: { max: 120, windowMs: MIN }, // GET /api/instance, per user
  write: { max: 120, windowMs: MIN }, // every other POST/PUT/PATCH/DELETE, per user
  "access-login": { max: 20, windowMs: MIN }, // desktop database access logins, per user
  "access-window": { max: 20, windowMs: MIN }, // desktop access windows, per user
  // Backups and dumps.
  "backup-write": { max: 20, windowMs: MIN }, // saving or removing a backup target, per user
  "backup-test": { max: 6, windowMs: MIN }, // "Test connection", per user
  "backup-run": { max: 6, windowMs: HOUR }, // "Back up now", per project
  restore: { max: 3, windowMs: HOUR }, // restore requests, per project
  dump: { max: 5, windowMs: HOUR }, // SQL dump requests, per user
  "dump-project": { max: 10, windowMs: HOUR }, // the same requests, per project
  // Polling a release run's log and lists, per user. Generous on purpose.
  relread: { max: 240, windowMs: MIN },
  "dump-file": { max: 10, windowMs: MIN }, // dump download attempts, per user
} as const satisfies Record<string, Group>;

export type GroupName = keyof typeof GROUPS;
export type KeyKind = "user" | "ip" | "project";

// The store is capped. When it passes MAX_KEYS, expired entries go first, then
// the least recently used. Dropping a live entry only forgives a client.
export const MAX_KEYS = 10_000;
const hits = new Map<string, number[]>();

export function storeSize(): number {
  return hits.size;
}

// Takes one hit. Returns null when allowed, or the seconds to wait.
export function consume(group: GroupName, id: string, now = Date.now()): number | null {
  const { max, windowMs } = GROUPS[group];
  const key = `${group}|${id}`;
  const recent = (hits.get(key) ?? []).filter((t) => now - t < windowMs);
  const oldest = recent[0];
  if (recent.length >= max && oldest !== undefined) {
    hits.delete(key);
    hits.set(key, recent);
    return Math.max(1, Math.ceil((windowMs - (now - oldest)) / 1000));
  }
  recent.push(now);
  hits.delete(key); // re-insert: Map order is least recently used first
  hits.set(key, recent);
  if (hits.size > MAX_KEYS) prune(now);
  return null;
}

// Over the cap: drop expired entries, then (still over) the least recently used
// down to 90% of the cap, so this O(n) sweep runs once per ~1000 inserts, not
// on every insert.
function prune(now: number) {
  for (const [k, v] of hits) {
    const group = k.slice(0, k.indexOf("|")) as GroupName;
    const windowMs = GROUPS[group]?.windowMs ?? MIN;
    if (v.every((t) => now - t >= windowMs)) hits.delete(k);
  }
  const target = Math.floor(MAX_KEYS * 0.9);
  if (hits.size <= MAX_KEYS) return;
  for (const k of hits.keys()) {
    if (hits.size <= target) break;
    hits.delete(k);
  }
}

function keyOf(c: Context<Env>, kind: KeyKind): string | null {
  if (kind === "user") return c.get("user")?.id ? `user:${c.get("user").id}` : null;
  if (kind === "project") return c.get("project")?.id ? `project:${c.get("project").id}` : null;
  return `ip:${c.get("clientIp") ?? "no-peer"}`;
}

export function limited(c: Context, retryAfter: number): Response {
  c.header("Retry-After", String(retryAfter));
  return c.json({ error: "rate_limited" as const }, 429);
}

export function limit(group: GroupName, kind: KeyKind): MiddlewareHandler<Env> {
  return async (c, next) => {
    const key = keyOf(c, kind);
    if (key) {
      const wait = consume(group, key);
      if (wait !== null) return limited(c, wait);
    }
    await next();
  };
}

const WRITE = new Set(["POST", "PUT", "PATCH", "DELETE"]);

// The default for everything else that writes, behind the gate. Routes with no
// session (auth, webhook, csp-report) have no user and are skipped here.
export const writeLimit: MiddlewareHandler<Env> = async (c, next) => {
  if (WRITE.has(c.req.method) && c.get("user")) {
    const wait = consume("write", `user:${c.get("user").id}`);
    if (wait !== null) return limited(c, wait);
  }
  await next();
};

// Tests only.
export function resetRateLimits() {
  hits.clear();
}
