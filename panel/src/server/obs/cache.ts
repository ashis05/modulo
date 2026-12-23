import { createHash } from "node:crypto";

// In-memory helpers for the observability API: the 15 s metrics cache, the 2 s
// coalescing of identical history requests, and per-user stream counters. All
// bounded; none is ever logged.

// ---- metrics cache (metrics hold no secrets) --------------------------------------

export const METRICS_TTL_MS = 15_000;
export const METRICS_MAX_ENTRIES = 200;

type CacheEntry<T> = { at: number; value: T };

export class TtlCache<T> {
  private m = new Map<string, CacheEntry<T>>();
  constructor(
    private ttlMs: number,
    private max: number,
  ) {}

  get(key: string, now = Date.now()): T | undefined {
    const e = this.m.get(key);
    if (!e) return undefined;
    if (now - e.at >= this.ttlMs) {
      this.m.delete(key);
      return undefined;
    }
    return e.value;
  }

  set(key: string, value: T, now = Date.now()): void {
    this.m.delete(key);
    if (this.m.size >= this.max) {
      for (const [k, e] of this.m) if (now - e.at >= this.ttlMs) this.m.delete(k);
      // Still full: drop the oldest (a Map keeps insertion order).
      while (this.m.size >= this.max) {
        const first = this.m.keys().next();
        if (first.done) break;
        this.m.delete(first.value);
      }
    }
    this.m.set(key, { at: now, value });
  }

  get size(): number {
    return this.m.size;
  }
  clear(): void {
    this.m.clear();
  }
}

// The key holds the target's id (unique platform-wide) so one target's numbers can
// never be served for another.
export const metricsKey = (target: "app" | "database", targetId: string, range: string) =>
  `${target}:${targetId}:${range}`;

// ---- coalescing identical history requests -----------------------------------------

export const COALESCE_MS = 2000;
export const COALESCE_MAX = 200;

export function bodyDigest(userId: string, targetId: string, canonical: string): string {
  return createHash("sha256").update(`${userId}\0${targetId}\0${canonical}`).digest("hex");
}

export type Shared<T> = {
  startedAt: number;
  waiters: number;
  ctrl: AbortController;
  promise: Promise<T>;
};

export class Coalescer<T> {
  private m = new Map<string, Shared<T>>();

  // Joins a request started within COALESCE_MS, or starts one with `start`.
  join(key: string, start: (signal: AbortSignal) => Promise<T>, now = Date.now()): Shared<T> {
    const e = this.m.get(key);
    if (e && now - e.startedAt < COALESCE_MS && !e.ctrl.signal.aborted) {
      e.waiters++;
      return e;
    }
    if (this.m.size >= COALESCE_MAX) {
      for (const [k, v] of this.m) if (now - v.startedAt >= COALESCE_MS) this.m.delete(k);
      if (this.m.size >= COALESCE_MAX) this.m.clear();
    }
    const ctrl = new AbortController();
    const entry: Shared<T> = { startedAt: now, waiters: 1, ctrl, promise: start(ctrl.signal) };
    this.m.set(key, entry);
    const forget = () => {
      const t = setTimeout(
        () => {
          if (this.m.get(key) === entry) this.m.delete(key);
        },
        Math.max(0, COALESCE_MS - (Date.now() - entry.startedAt)),
      );
      t.unref();
    };
    entry.promise.then(forget, forget);
    return entry;
  }

  // A caller went away. The last one out aborts the shared request.
  leave(e: Shared<T>): void {
    e.waiters--;
    if (e.waiters <= 0) e.ctrl.abort();
  }

  get size(): number {
    return this.m.size;
  }
}

// ---- stream counters -----------------------------------------------------------------

export const MAX_STREAMS = 20; // per process
export const MAX_STREAMS_PER_USER = 6;

const perUser = new Map<string, number>();
let total = 0;

// Returns a release function, or null when a cap is hit.
export function acquireStream(userId: string): (() => void) | null {
  const n = perUser.get(userId) ?? 0;
  if (total >= MAX_STREAMS || n >= MAX_STREAMS_PER_USER) return null;
  perUser.set(userId, n + 1);
  total++;
  let done = false;
  return () => {
    if (done) return;
    done = true;
    total--;
    const k = (perUser.get(userId) ?? 1) - 1;
    if (k <= 0) perUser.delete(userId);
    else perUser.set(userId, k);
  };
}

export function openStreams(): { total: number; users: number } {
  return { total, users: perUser.size };
}
