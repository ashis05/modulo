import type { DbResultBody } from "@shared/contracts";
import { useCallback, useEffect, useRef, useState } from "react";

// Transport for the database browser against the panel API.
//
// Rules this file keeps:
//  - Nothing here touches localStorage, sessionStorage, the URL or the TanStack
//    query cache. Results live in React state only and are dropped on unmount.
//  - Rows and SQL are only ever sent in a POST body, never in a path.
//  - Row data is untrusted text. Nothing in here turns it into HTML.
//
// Flow: POST waits up to 20 s for the answer. A 202 `{id}` means "still working":
// poll GET .../requests/:id every 500 ms, backing off to 2 s. The result is
// delivered once. Cancel is POST .../requests/:id/cancel.

export type DbRunKind = "read" | "write";

// A failure with one of the fixed API codes (never a message from a
// database; those only arrive inside a result body).
export class DbRequestError extends Error {
  constructor(
    readonly code: string,
    readonly status = 0,
  ) {
    super(code);
  }
}

const MESSAGES: Record<string, string> = {
  not_found: "That database or request no longer exists. Run it again.",
  too_many: "You already have 3 requests running. Wait for one to finish, or cancel it.",
  rate_limited: "You're going too fast. Wait a minute, then try again.",
  busy: "The database is busy with another request. Try again in a moment.",
  timeout: "The database took too long to answer. Narrow the filters, or try again.",
  refused: "That isn't allowed here.",
  needs_confirm: "That change needs a confirmation first.",
  row_changed:
    "A row changed or was removed since you loaded it, so nothing was applied. Refresh and try again.",
  bad_request: "That request isn't valid. Check the statement and try again.",
  bad_value: "A value doesn't fit its column. Check it and try again.",
  db_unreachable: "modulo can't reach the database. It may be starting or restarting.",
  too_large: "The answer is too large to show. Narrow it with filters or a LIMIT.",
  read_only_guard: "Writes are blocked because this database is over 120% of its quota.",
  not_configured: "The database browser isn't set up on this server yet.",
  forbidden: "You don't have the role for that.",
  interrupted:
    "The request was interrupted. If it was a change, it may have been applied: check before running it again.",
  failed: "The request failed. Try again.",
  write_unknown:
    "modulo lost the answer to this change. It may have been applied: check the data before running it again.",
  cancelled: "The request was cancelled.",
  internal: "Something went wrong on the server. Try again.",
  invalid_input: "That request isn't valid. Check it and try again.",
  unauthenticated: "Your session has ended. Sign in again.",
  not_implemented: "The database browser isn't available on this server yet.",
};

export function dbErrorMessage(err: unknown): string {
  if (err instanceof DbRequestError) {
    if (/^sqlstate:[0-9A-Z]{5}$/.test(err.code)) {
      return "The database refused that statement. Check it and try again.";
    }
    return MESSAGES[err.code] ?? "Something went wrong. Try again.";
  }
  if (err instanceof TypeError) return "Can't reach the server. Check your connection.";
  return "Something went wrong. Try again.";
}

type Fetch = typeof fetch;

export type Transport = {
  slug: string;
  db: string;
  fetch?: Fetch;
  pollMs?: number; // first poll delay; tests use a small one
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
};

export const POLL_FIRST_MS = 500;
export const POLL_MAX_MS = 2000;

export function pollDelay(attempt: number, first = POLL_FIRST_MS): number {
  return Math.min(POLL_MAX_MS, Math.round(first * 1.5 ** attempt));
}

const base = (t: Transport) =>
  `/api/projects/${encodeURIComponent(t.slug)}/databases/${encodeURIComponent(t.db)}/browse`;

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

function failure(res: Response, body: Record<string, unknown>): DbRequestError {
  const code = typeof body.error === "string" ? body.error : "internal";
  return new DbRequestError(
    res.status === 429 && code === "internal" ? "too_many" : code,
    res.status,
  );
}

// The API contract does not fix whether the result is the body itself or wrapped; accept both.
export function extractResult(body: Record<string, unknown>): DbResultBody {
  const inner = body.result;
  const r = inner && typeof inner === "object" ? inner : body;
  return r as DbResultBody;
}

export async function cancelRequest(t: Transport, id: string): Promise<void> {
  try {
    await (t.fetch ?? fetch)(`${base(t)}/requests/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
      credentials: "same-origin",
    });
  } catch {
    // Best effort: the request also expires on its own.
  }
}

// Sends one request and waits for its answer. On abort it cancels the request
// (when it has an id) and rejects with an AbortError.
export async function runRequest(
  t: Transport,
  kind: DbRunKind,
  body: unknown,
  signal?: AbortSignal,
): Promise<DbResultBody> {
  const f = t.fetch ?? fetch;
  const sleep = t.sleep ?? defaultSleep;
  let id: string | undefined;
  let sent = false; // the POST may have reached the server
  try {
    sent = true;
    const res = await f(`${base(t)}/${kind}`, {
      method: "POST",
      credentials: "same-origin",
      headers: { "content-type": "application/json" },
      cache: "no-store",
      body: JSON.stringify(body),
      signal,
    });
    const first = await readJson(res);
    if (res.status === 200) return extractResult(first);
    if (res.status !== 202) throw failure(res, first);
    if (typeof first.id !== "string") throw new DbRequestError("internal", 202);
    id = first.id;
    for (let attempt = 0; ; attempt++) {
      await sleep(pollDelay(attempt, t.pollMs), signal);
      const poll = await f(`${base(t)}/requests/${encodeURIComponent(id)}`, {
        credentials: "same-origin",
        cache: "no-store",
        signal,
      });
      const data = await readJson(poll);
      if (poll.status === 200) return extractResult(data);
      if (poll.status !== 202) throw failure(poll, data);
    }
  } catch (err) {
    if (signal?.aborted && id) await cancelRequest(t, id);
    if (kind === "write" && sent) throw lostWrite(err, id !== undefined);
    throw err;
  }
}

const NOT_APPLIED = new Set([
  "refused",
  "row_changed", // the whole batch was rolled back
  "forbidden",
  "needs_confirm",
  "bad_request",
  "bad_value",
  "read_only_guard",
  "db_unreachable",
  "busy",
  "not_configured", // the helper image could not be fetched: nothing ran
]);

// A write whose answer never arrived may still have been applied. Errors that
// prove it was not (the API refused it before queueing it) pass through; the
// rest become one code that says "check the data first".
export function lostWrite(err: unknown, queued: boolean): unknown {
  if (err instanceof DOMException && err.name === "AbortError") return err;
  if (err instanceof DbRequestError) {
    if (err.code === "interrupted") return err; // already says it may have applied
    if (!queued && err.status > 0 && err.status < 500) return err; // refused up front
    // The agent ended it with a code that says nothing ran.
    if (queued && err.status === 422 && NOT_APPLIED.has(err.code)) return err;
    if (!queued && err.code === "busy" && err.status === 503) return err; // key not held: refused
    if (!queued && err.code === "not_configured") return err;
    return new DbRequestError("write_unknown", err.status);
  }
  if (err instanceof TypeError) return new DbRequestError("write_unknown", 0);
  return err;
}

// ---- hook -------------------------------------------------------------------

export type RunState =
  | { phase: "idle" }
  | { phase: "running"; startedAt: number }
  | { phase: "done"; result: DbResultBody; wallMs: number }
  | { phase: "failed"; error: DbRequestError | Error };

// One request at a time per hook. Starting a new one cancels the old one, so
// a slow answer can never overwrite a newer one. The state (and with it every
// row and statement) is dropped on unmount.
export function useDbRun(slug: string, db: string) {
  const [state, setState] = useState<RunState>({ phase: "idle" });
  const ctl = useRef<AbortController | null>(null);
  const seq = useRef(0);

  const cancel = useCallback(() => {
    seq.current++;
    ctl.current?.abort();
    ctl.current = null;
    setState({ phase: "idle" });
  }, []);

  const reset = cancel;

  const run = useCallback(
    async (kind: DbRunKind, body: unknown): Promise<DbResultBody | undefined> => {
      ctl.current?.abort();
      const mine = ++seq.current;
      const c = new AbortController();
      ctl.current = c;
      const startedAt = Date.now();
      setState({ phase: "running", startedAt });
      try {
        const result = await runRequest({ slug, db }, kind, body, c.signal);
        if (seq.current !== mine) return undefined;
        setState({ phase: "done", result, wallMs: Date.now() - startedAt });
        return result;
      } catch (error) {
        if (
          seq.current !== mine ||
          (error instanceof DOMException && error.name === "AbortError")
        ) {
          return undefined;
        }
        setState({ phase: "failed", error: error as Error });
        return undefined;
      }
    },
    [slug, db],
  );

  useEffect(
    () => () => {
      seq.current++;
      ctl.current?.abort();
    },
    [],
  );

  return { state, run, cancel, reset };
}

// ---- statements -------------------------------------------------------------
// The agent's lexer, splitter and classifier are ported in @shared/sql; the
// console's planning (selection, built-in lookups, confirmations) is in
// ./consoleRun.

// ---- formatting -------------------------------------------------------------

export function formatCount(n: number): string {
  return new Intl.NumberFormat("en-US").format(n);
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${n} bytes`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

// Redis TTL as the server answers: -1 no expiry, -2 key is gone.
export function formatTtl(ttl: number | undefined): string {
  if (ttl === undefined || ttl === -1) return "No expiry";
  if (ttl === -2) return "Gone";
  const s = Math.max(0, Math.round(ttl));
  if (s < 60) return `${s} s`;
  if (s < 3600) return `${Math.round(s / 60)} min`;
  if (s < 86400) return `${Math.round(s / 3600)} h`;
  return `${Math.round(s / 86400)} d`;
}
