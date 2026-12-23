import type { ObsTailBatch } from "@shared/contracts";
import { NO_RECONNECT, ObsError } from "./obs";

// Transport for the Logs and Metrics screens.
//
//  - A query POST answers 200 with the result, or 202 {id, status}: poll
//    GET .../query/:id. A result is delivered ONCE, so nothing here retries a
//    poll that returned one, and leaving DELETEs the request.
//  - A live tail is POST logs/tail, then an EventSource on .../stream. Events are
//    `batch`, `gone` {reason} and `end` {reason}. The browser reconnects by itself
//    (with Last-Event-ID) until the stream is closed.
//
// Nothing here touches localStorage, the URL or the console.

type Fetch = typeof fetch;

export type QueryDeps = {
  fetch?: Fetch;
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  onPending?: (status: "queued" | "running") => void;
};

export function pollDelay(attempt: number): number {
  return Math.min(2000, Math.round(500 * 1.5 ** attempt));
}

function defaultSleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(new DOMException("aborted", "AbortError"));
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException("aborted", "AbortError"));
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

async function readJson(res: Response): Promise<Record<string, unknown>> {
  try {
    const body: unknown = await res.json();
    return body && typeof body === "object" ? (body as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

const codeOf = (body: Record<string, unknown>) =>
  typeof body.error === "string" ? body.error : "internal";

const failure = (res: Response, body: Record<string, unknown>) =>
  new ObsError(codeOf(body), res.status);

async function cancelQuery(f: Fetch, url: string): Promise<void> {
  try {
    await f(url, { method: "DELETE", credentials: "same-origin", keepalive: true });
  } catch {
    // Best effort: the request also expires on its own.
  }
}

export async function runObsQuery<T>(
  base: string,
  kind: "logs" | "metrics",
  body: unknown,
  signal?: AbortSignal,
  deps: QueryDeps = {},
): Promise<T> {
  const f = deps.fetch ?? fetch;
  const sleep = deps.sleep ?? defaultSleep;
  const url = `${base}/${kind}/query`;
  let id: string | undefined;
  try {
    const res = await f(url, {
      method: "POST",
      credentials: "same-origin",
      headers: { "content-type": "application/json" },
      cache: "no-store",
      body: JSON.stringify(body),
      signal,
    });
    const first = await readJson(res);
    if (res.status === 200) return first as T;
    if (res.status !== 202 || typeof first.id !== "string") throw failure(res, first);
    id = first.id;
    deps.onPending?.(first.status === "running" ? "running" : "queued");
    for (let attempt = 0; ; attempt++) {
      await sleep(pollDelay(attempt), signal);
      const poll = await f(`${url}/${encodeURIComponent(id)}`, {
        credentials: "same-origin",
        cache: "no-store",
        signal,
      });
      const data = await readJson(poll);
      if (poll.status === 200) return data as T;
      if (poll.status === 404) throw new ObsError("gone", 404);
      if (poll.status !== 202) throw failure(poll, data);
      deps.onPending?.(data.status === "running" ? "running" : "queued");
    }
  } catch (err) {
    if (signal?.aborted && id) await cancelQuery(f, `${url}/${encodeURIComponent(id)}`);
    throw err;
  }
}

// ---- live tail ---------------------------------------------------------------------------

export type TailState =
  | { status: "connecting" }
  | { status: "live" }
  | { status: "reconnecting" }
  | { status: "stopped"; reason: string };

// Why a stopped tail stopped, for the screen. `expired` is the 30 minute limit.
export const RESUMABLE = new Set(["expired", "cancelled", "tail_limit", "rate_limited", "failed"]);

type ES = {
  readyState: number;
  close(): void;
  addEventListener(type: string, fn: (e: MessageEvent) => void): void;
  onopen: ((e: Event) => void) | null;
  onerror: ((e: Event) => void) | null;
};

export type TailDeps = {
  fetch?: Fetch;
  eventSource?: (url: string) => ES;
  setTimer?: (fn: () => void, ms: number) => unknown;
  clearTimer?: (t: unknown) => void;
  backoff?: number[]; // ms, per consecutive failure
};

export type TailHandlers = {
  onBatch(b: ObsTailBatch): void;
  onGap(): void; // a "history gap" marker belongs here
  onState(s: TailState): void;
};

const RESTART_REASONS = new Set(["agent_restart", "interrupted", "timeout", "busy"]);
const BACKOFF = [1000, 2000, 5000, 10_000, 20_000];
const MAX_RESTARTS = 5;

export class TailSession {
  private id: string | null = null;
  private es: ES | null = null;
  private timer: unknown = null;
  private closed = false;
  private failures = 0;
  private lastSeq = -1;
  private generation = 0;
  private readonly f: Fetch;

  constructor(
    private readonly base: string,
    private readonly h: TailHandlers,
    private readonly d: TailDeps = {},
  ) {
    this.f = d.fetch ?? ((...a) => fetch(...a));
  }

  start(): void {
    this.closed = false;
    void this.open(false);
  }

  // Closes the stream and ends the tail on the server. Safe to call twice.
  stop(): void {
    this.closed = true;
    this.generation++;
    if (this.timer !== null) (this.d.clearTimer ?? clearTimeout)(this.timer as never);
    this.timer = null;
    this.es?.close();
    this.es = null;
    this.release();
  }

  private release(): void {
    const id = this.id;
    this.id = null;
    if (id) void this.del(id);
  }

  private async del(id: string): Promise<void> {
    try {
      await this.f(`${this.base}/logs/tail/${encodeURIComponent(id)}`, {
        method: "DELETE",
        credentials: "same-origin",
        keepalive: true,
      });
    } catch {
      // The agent also ends a tail 30 s after nobody bumps it.
    }
  }

  private stopWith(reason: string): void {
    this.closed = true;
    this.es?.close();
    this.es = null;
    this.release();
    this.h.onState({ status: "stopped", reason });
  }

  // After a lost tail: say so, then open a new one (backoff), a few times at most.
  private restart(gap: boolean): void {
    this.es?.close();
    this.es = null;
    this.release();
    if (gap) this.h.onGap();
    if (this.closed) return;
    if (this.failures >= MAX_RESTARTS) {
      this.stopWith("failed");
      return;
    }
    const wait = (this.d.backoff ?? BACKOFF)[Math.min(this.failures, BACKOFF.length - 1)] ?? 1000;
    this.failures++;
    this.h.onState({ status: "reconnecting" });
    this.timer = (this.d.setTimer ?? setTimeout)(() => {
      this.timer = null;
      void this.open(true);
    }, wait);
  }

  private async open(again: boolean): Promise<void> {
    const gen = ++this.generation;
    this.lastSeq = -1;
    if (!again) this.h.onState({ status: "connecting" });
    let id: string;
    try {
      const res = await this.f(`${this.base}/logs/tail`, {
        method: "POST",
        credentials: "same-origin",
        headers: { "content-type": "application/json" },
        cache: "no-store",
        body: "{}",
      });
      const body = await readJson(res);
      if (this.closed || gen !== this.generation) {
        // Stopped while the POST was in flight: do not leave the tail behind.
        if (res.status === 201 && typeof body.id === "string") void this.del(body.id);
        return;
      }
      if (res.status !== 201 || typeof body.id !== "string") {
        const code = codeOf(body);
        if (res.status === 401) return this.stopWith("signed_out");
        if (res.status === 403) return this.stopWith("forbidden");
        if (res.status === 429 || res.status === 404 || res.status === 400) {
          return this.stopWith(res.status === 429 ? code : "not_found");
        }
        return this.restart(false); // 5xx: try again
      }
      id = body.id;
    } catch {
      if (this.closed || gen !== this.generation) return;
      return this.restart(false); // the network blinked
    }
    this.id = id;
    const es = (this.d.eventSource ?? ((u: string) => new EventSource(u) as unknown as ES))(
      `${this.base}/logs/tail/${encodeURIComponent(id)}/stream`,
    );
    this.es = es;
    es.onopen = () => {
      if (gen !== this.generation) return;
      this.h.onState({ status: "live" });
    };
    es.addEventListener("batch", (e) => {
      if (gen !== this.generation) return;
      let b: ObsTailBatch;
      try {
        b = JSON.parse(e.data) as ObsTailBatch;
      } catch {
        return;
      }
      if (typeof b.seq === "number") {
        if (b.seq <= this.lastSeq) return; // a replay after a reconnect
        this.lastSeq = b.seq;
      }
      this.failures = 0;
      this.h.onState({ status: "live" });
      this.h.onBatch(b);
    });
    es.addEventListener("gone", () => {
      if (gen !== this.generation) return;
      this.restart(true);
    });
    es.addEventListener("end", (e) => {
      if (gen !== this.generation) return;
      let reason = "failed";
      try {
        const r = (JSON.parse(e.data) as { reason?: unknown }).reason;
        if (typeof r === "string") reason = r;
      } catch {
        // keep the default
      }
      if (NO_RECONNECT.has(reason)) return this.stopWith(reason);
      if (RESTART_REASONS.has(reason)) return this.restart(true);
      this.stopWith(reason);
    });
    es.onerror = () => {
      if (gen !== this.generation) return;
      // CONNECTING: the browser is retrying with Last-Event-ID. CLOSED: the server
      // refused the stream. Ask why, so the person gets a clear message.
      if (es.readyState === 2) void this.refused(id, gen);
      else this.h.onState({ status: "reconnecting" });
    };
  }

  private async refused(id: string, gen: number): Promise<void> {
    const ctl = new AbortController();
    let code = "failed";
    let again = false;
    try {
      const res = await this.f(`${this.base}/logs/tail/${encodeURIComponent(id)}/stream`, {
        credentials: "same-origin",
        cache: "no-store",
        headers: { accept: "text/event-stream" },
        signal: ctl.signal,
      });
      if (res.ok)
        again = true; // it works now: a blip, open a fresh tail
      else if (res.status === 401) code = "signed_out";
      else if (res.status === 403) code = "forbidden";
      else if (res.status === 404)
        again = true; // the tail is gone
      else code = codeOf(await readJson(res));
    } catch {
      again = true;
    } finally {
      ctl.abort();
    }
    if (this.closed || gen !== this.generation) return;
    if (again) return this.restart(true);
    this.stopWith(code);
  }
}
