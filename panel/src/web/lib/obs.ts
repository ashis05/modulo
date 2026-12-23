import type { ObsLogLine, ObsMark } from "@shared/contracts";

// Pure helpers shared by Logs, Metrics and Crashes.
//
// Log text is untrusted: it is whatever an app printed. Nothing here (or in the
// components that use it) turns it into HTML, puts it in the URL, localStorage
// or the console. `sanitizeLine` is the one place that makes it safe to show.

export type ObsTarget = { kind: "app" | "database"; slug: string; name: string };

export const obsBase = (t: ObsTarget): string =>
  `/api/projects/${encodeURIComponent(t.slug)}/${t.kind === "app" ? "apps" : "databases"}/${encodeURIComponent(t.name)}`;

// ---- untrusted text ------------------------------------------------------------

// CSI (ESC [ ... final), OSC (ESC ] ... BEL or ST) and the other two-byte escapes,
// plus the 8-bit CSI. They are removed: colours are not shown, and no sequence
// can move the cursor or set a title.
const ANSI =
  // biome-ignore lint/suspicious/noControlCharactersInRegex: matching escape sequences is the point
  /\u001b(?:\[[0-?]*[ -/]*[@-~]|\][^\u0007\u001b]*(?:\u0007|\u001b\\)?|[@-Z\\-_])|\u009b[0-?]*[ -/]*[@-~]/g;

// Zero-width and direction controls. A bidi override can make a line read
// backwards or hide text, so they are shown as a visible code instead.
const INVISIBLE = new Set([
  0x061c, 0x200b, 0x200c, 0x200d, 0x200e, 0x200f, 0x2028, 0x2029, 0x202a, 0x202b, 0x202c, 0x202d,
  0x202e, 0x2060, 0x2061, 0x2062, 0x2063, 0x2064, 0x2066, 0x2067, 0x2068, 0x2069, 0xfeff,
]);

export function sanitizeLine(text: string): string {
  const s = text.replace(ANSI, "");
  let out = "";
  for (const ch of s) {
    const c = ch.codePointAt(0) as number;
    if (c === 0x09) out += "    ";
    else if (c < 0x20)
      out += String.fromCodePoint(0x2400 + c); // a visible control picture
    else if (c === 0x7f) out += "␡";
    else if (c >= 0x80 && c <= 0x9f) out += "�";
    else if (INVISIBLE.has(c)) out += `‹U+${c.toString(16).toUpperCase().padStart(4, "0")}›`;
    else out += ch;
  }
  return out;
}

// ---- entries ---------------------------------------------------------------------

export type Entry =
  | { id: number; kind: "line"; ts: string; stream: string; text: string }
  | { id: number; kind: "mark"; ts: string; mark: string; text: string };

export const MAX_LIVE_ENTRIES = 5000;
export const MAX_HISTORY_ENTRIES = 5000;

// Fixed wording for the agent's markers. The marker's own text is never shown.
export function markText(m: ObsMark): string {
  const dep = m.deployment ? sanitizeLine(m.deployment).slice(0, 12) : "";
  switch (m.kind) {
    case "deploy":
      return dep ? `deployment ${dep} went live` : "a new deployment went live";
    case "crash":
      return "the container crashed";
    case "stopped":
      return "the container stopped";
    case "gap":
      return "history gap: some lines may be missing";
    case "skipped":
      return `skipped ${m.count ?? 0} lines`;
    default:
      return "marker";
  }
}

export function lineEntry(id: number, l: ObsLogLine): Entry {
  return { id, kind: "line", ts: l.ts, stream: l.stream, text: sanitizeLine(l.text) };
}

export function markEntry(id: number, m: ObsMark): Entry {
  return { id, kind: "mark", ts: m.ts, mark: m.kind, text: markText(m) };
}

export function gapEntry(id: number, ts: string, text = "history gap: some lines may be missing") {
  return { id, kind: "mark", ts, mark: "gap", text } satisfies Entry;
}

// Keep the newest `cap` entries. `dropped` says how many fell off the front.
export function capEntries(entries: Entry[], cap: number): { entries: Entry[]; dropped: number } {
  if (entries.length <= cap) return { entries, dropped: 0 };
  return { entries: entries.slice(entries.length - cap), dropped: entries.length - cap };
}

export type StreamFilter = "all" | "stdout" | "stderr";

// Live only: History has no stream information. Marks always stay.
export function filterStream(entries: Entry[], f: StreamFilter): Entry[] {
  if (f === "all") return entries;
  return entries.filter((e) => e.kind === "mark" || e.stream === f);
}

// Lines (oldest first) and markers merged by time. Equal times keep their order.
export function mergeEntries(
  lines: ObsLogLine[],
  marks: ObsMark[] | undefined,
  nextId: () => number,
): Entry[] {
  const items: { t: number; i: number; e: Entry }[] = [];
  let i = 0;
  for (const l of lines) items.push({ t: Date.parse(l.ts), i: i++, e: lineEntry(nextId(), l) });
  for (const m of marks ?? [])
    items.push({ t: Date.parse(m.ts), i: i++, e: markEntry(nextId(), m) });
  items.sort((a, b) =>
    Number.isNaN(a.t) || Number.isNaN(b.t) ? a.i - b.i : a.t - b.t || a.i - b.i,
  );
  return items.map((x) => x.e);
}

// A history page is newest first; the screen reads oldest first.
export function pageToEntries(
  lines: ObsLogLine[],
  marks: ObsMark[] | undefined,
  nextId: () => number,
): Entry[] {
  return mergeEntries([...lines].reverse(), marks, nextId);
}

// ---- time ---------------------------------------------------------------------------

const p2 = (n: number) => String(n).padStart(2, "0");

export function clock(ts: string, withDate = false): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return "";
  const t = `${p2(d.getHours())}:${p2(d.getMinutes())}:${p2(d.getSeconds())}`;
  return withDate ? `${p2(d.getMonth() + 1)}-${p2(d.getDate())} ${t}` : t;
}

export function shortTime(ts: string | number): string {
  const d = new Date(typeof ts === "number" ? ts * 1000 : ts);
  if (Number.isNaN(d.getTime())) return "";
  return `${p2(d.getHours())}:${p2(d.getMinutes())}`;
}

export function longTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${d.toLocaleDateString(undefined, { month: "short", day: "numeric" })} ${p2(d.getHours())}:${p2(d.getMinutes())}`;
}

// "Show logs around this time": two minutes before to thirty seconds after.
export function aroundWindow(iso: string): { from: string; to: string } | null {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return null;
  return { from: new Date(t - 120_000).toISOString(), to: new Date(t + 30_000).toISOString() };
}

// A window from the URL (a crash row's link): both times valid, in order, at most 31
// days. Anything else is ignored, never shown or sent.
export function windowFromSearch(from?: string, to?: string): { from: string; to: string } | null {
  if (!from || !to) return null;
  const f = Date.parse(from);
  const t = Date.parse(to);
  if (Number.isNaN(f) || Number.isNaN(t) || f >= t || t - f > 31 * 86_400_000) return null;
  return { from: new Date(f).toISOString(), to: new Date(t).toISOString() };
}

export function windowLabel(from: string, to: string): string {
  return `${longTime(from)} to ${longTime(to)}`;
}

export function uptimeLabel(seconds: number | null | undefined): string {
  if (seconds === null || seconds === undefined) return "unknown";
  if (seconds < 60) return `${seconds} s`;
  if (seconds < 3600) return `${Math.round(seconds / 60)} min`;
  if (seconds < 86_400) return `${(seconds / 3600).toFixed(seconds < 36_000 ? 1 : 0)} h`;
  return `${(seconds / 86_400).toFixed(1)} d`;
}

// ---- download --------------------------------------------------------------------------

// Client side only. Lines are already sanitised.
export function downloadText(entries: Entry[], withStream: boolean): string {
  const out: string[] = [];
  for (const e of entries) {
    if (e.kind === "mark") out.push(`${e.ts} -- ${e.text} --`);
    else out.push(`${e.ts} ${withStream && e.stream ? `[${e.stream}] ` : ""}${e.text}`);
  }
  return `${out.join("\n")}\n`;
}

// ---- units -----------------------------------------------------------------------------

export function fmtBytes(n: number): string {
  const a = Math.abs(n);
  if (a < 1024) return `${Math.round(n)} B`;
  if (a < 1024 ** 2) return `${(n / 1024).toFixed(1)} KB`;
  if (a < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(a < 100 * 1024 ** 2 ? 1 : 0)} MB`;
  return `${(n / 1024 ** 3).toFixed(2)} GB`;
}

export function fmtRate(n: number): string {
  const a = Math.abs(n);
  if (a < 1024) return `${n.toFixed(0)} B/s`;
  if (a < 1024 ** 2) return `${(n / 1024).toFixed(1)} KB/s`;
  return `${(n / 1024 ** 2).toFixed(1)} MB/s`;
}

// CPU arrives in cores. It is shown as a share of one core, like `docker stats`.
export function fmtCpu(cores: number): string {
  const p = cores * 100;
  return `${p < 10 ? p.toFixed(1) : p.toFixed(0)}%`;
}

export function fmtCoresLimit(cores: number): string {
  return `${Number(cores.toFixed(2))} core${cores === 1 ? "" : "s"}`;
}

export const SERIES_FORMAT: Record<string, (n: number) => string> = {
  cores: fmtCpu,
  bytes: fmtBytes,
  bytes_per_second: fmtRate,
};

export const fmtUnit = (unit: string, n: number): string =>
  (SERIES_FORMAT[unit] ?? ((v: number) => String(v)))(n);

// ---- crashes --------------------------------------------------------------------------

export type CrashRow = {
  id: number;
  kind: string;
  exitCode: number | null;
  oomKilled: boolean | null;
  restartCount: number | null;
  uptimeSeconds: number | null;
  occurredAt: string;
  deploymentId: string | null;
  lastLines?: string | null;
};

export function crashLabel(c: Pick<CrashRow, "kind" | "exitCode" | "restartCount">): string {
  switch (c.kind) {
    case "exit":
      return c.exitCode === null ? "Exited" : `Exit code ${c.exitCode}`;
    case "oom":
      return "Out of memory";
    case "restart_loop":
      return c.restartCount ? `Restart loop (${c.restartCount} restarts)` : "Restart loop";
    case "missed":
      return "Restarted while modulo wasn't watching";
    default:
      return "Stopped";
  }
}

export function nearestCrash(crashes: CrashRow[], tsSeconds: number): CrashRow | null {
  let best: CrashRow | null = null;
  let bestD = Number.POSITIVE_INFINITY;
  for (const c of crashes) {
    const d = Math.abs(Date.parse(c.occurredAt) / 1000 - tsSeconds);
    if (d < bestD) {
      best = c;
      bestD = d;
    }
  }
  return best;
}

export const crashesIn24h = (crashes: CrashRow[], now = Date.now()): number =>
  crashes.filter((c) => now - Date.parse(c.occurredAt) <= 86_400_000).length;

// The last lines are one text column; show at most 20 lines, each sanitised.
export function crashLines(text: string): string[] {
  return text
    .split("\n")
    .slice(-20)
    .map((l) => sanitizeLine(l));
}

// A deployment marker carries the short id (the last 8 hex of the deployment id).
export function findDeployment(short: string | undefined, ids: string[]): string | undefined {
  if (!short) return undefined;
  const s = short.toLowerCase();
  return ids.find((id) => id.toLowerCase().endsWith(s) || id.toLowerCase().startsWith(s));
}

// What clicking a graph marker does: open a deployment, or find the crash row.
export type MarkerAction = { type: "deployment"; id: string } | { type: "crash"; ts: number };

export function markerAction(
  m: ObsMark,
  deploymentFor: (short: string | undefined) => string | undefined,
): MarkerAction | null {
  const ts = Date.parse(m.ts) / 1000;
  if (m.kind === "crash") return Number.isNaN(ts) ? null : { type: "crash", ts };
  if (m.kind === "deploy") {
    const id = deploymentFor(m.deployment);
    return id ? { type: "deployment", id } : null;
  }
  return null;
}

// ---- messages ----------------------------------------------------------------------------

export class ObsError extends Error {
  constructor(
    readonly code: string,
    readonly status = 0,
  ) {
    super(code);
  }
}

const MESSAGES: Record<string, string> = {
  backend_unavailable: "Log and metric history isn't answering right now. Try again in a moment.",
  not_configured: "Logs and metrics aren't set up on this server yet.",
  not_implemented: "Logs and metrics aren't available on this server yet.",
  too_large: "That answer was too large to show. Narrow the range or the search.",
  bad_request: "That request isn't valid. Check the search and range.",
  busy: "The agent is busy with another request. Try again in a moment.",
  forbidden: "You no longer have the role for this. Ask a project admin.",
  blocked: "Your access to modulo was removed.",
  signed_out: "Your session has ended. Sign in again.",
  unauthenticated: "Your session has ended. Sign in again.",
  timeout: "The search took too long. Narrow the range or the search, then try again.",
  expired: "That answer expired. Run it again.",
  gone: "That answer expired. Run it again.",
  interrupted: "The request was interrupted. Run it again.",
  agent_restart: "The agent restarted. Run it again.",
  no_container: "Nothing is running here yet.",
  redaction_failed:
    "Modulo could not load the secret values it hides from logs, so it showed no lines. Try again in a moment.",
  tail_limit:
    "Too many live views are open (3 for you, 5 for this one). Close one in another tab, then try again.",
  rate_limited: "You're searching too fast. Wait a moment, then try again.",
  too_many_open:
    "You already have the most searches running at once (2 for logs, 3 for metrics). Wait for one to finish, or cancel it.",
  too_many_streams: "Too many live views are open in this browser. Close one, then try again.",
  not_found: "That doesn't exist, or you don't have access to it.",
  cancelled: "Cancelled.",
  failed: "The request failed. Try again.",
  internal: "Something went wrong on the server. Try again.",
};

export function obsErrorMessage(err: unknown): string {
  if (err instanceof ObsError) return MESSAGES[err.code] ?? "Something went wrong. Try again.";
  if (err instanceof TypeError) return "Can't reach the server. Check your connection.";
  return "Something went wrong. Try again.";
}

// These end the live view for good: reconnecting would only repeat the refusal.
export const NO_RECONNECT = new Set(["forbidden", "blocked", "signed_out"]);

export const isRateLimit = (code: string) =>
  code === "tail_limit" ||
  code === "rate_limited" ||
  code === "too_many_open" ||
  code === "too_many_streams";

// What the empty Live view says while it waits. `online` is the agent health
// answer (undefined while unknown); `quiet` is "no lines for a while".
export function liveWaitingText(online: boolean | undefined, quiet: boolean): string {
  if (online === false) return "The agent is offline";
  return quiet ? "Waiting for lines. The app may be quiet." : "Waiting for lines…";
}
