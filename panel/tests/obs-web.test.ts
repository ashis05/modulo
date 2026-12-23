import type { ObsMetricsResult } from "@shared/contracts";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Tooltip } from "radix-ui";
import { createElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { CrashCardView, CrashRows } from "../src/web/components/obs/CrashList";
import { bodyOf } from "../src/web/components/obs/HistoryLogs";
import { batchEntries, stopMessage } from "../src/web/components/obs/LiveLogs";
import { LogList } from "../src/web/components/obs/LogList";
import { LogsPanel, logsNotice } from "../src/web/components/obs/LogsPanel";
import { MetricChart } from "../src/web/components/obs/MetricChart";
import { StatCardsView } from "../src/web/components/obs/MetricStats";
import { MetricsView } from "../src/web/components/obs/MetricsPanel";
import {
  aroundWindow,
  type CrashRow,
  capEntries,
  crashesIn24h,
  crashLabel,
  downloadText,
  type Entry,
  filterStream,
  findDeployment,
  fmtBytes,
  fmtCoresLimit,
  fmtCpu,
  fmtRate,
  lineEntry,
  liveWaitingText,
  markerAction,
  mergeEntries,
  nearestCrash,
  ObsError,
  obsErrorMessage,
  pageToEntries,
  sanitizeLine,
  windowFromSearch,
} from "../src/web/lib/obs";
import { gaps, niceMax, paths, runs, scaleTop } from "../src/web/lib/obsChart";
import { runObsQuery, TailSession, type TailState } from "../src/web/lib/obsRequest";
import {
  AGENT_HEALTH_REFRESH_MS,
  agentHealthRefetchMs,
  metricsRefetchMs,
} from "../src/web/lib/queries";

const html = (n: ReactNode, qc = new QueryClient()) =>
  renderToStaticMarkup(
    createElement(QueryClientProvider, { client: qc }, createElement(Tooltip.Provider, null, n)),
  );
const ids = () => {
  let i = 0;
  return () => i++;
};

// Nothing in these tests (or the code under test) may write log text to the console.
let spies: ReturnType<typeof vi.spyOn>[] = [];
beforeEach(() => {
  spies = (["log", "info", "warn", "error", "debug"] as const).map((m) =>
    vi.spyOn(console, m).mockImplementation(() => {}),
  );
});
afterEach(() => {
  for (const s of spies) expect(s).not.toHaveBeenCalled();
  vi.restoreAllMocks();
});

// ---- untrusted text -----------------------------------------------------------------

describe("log text is inert", () => {
  it("strips ANSI and neutralises control and bidi characters", () => {
    expect(sanitizeLine("\u001b[31mred\u001b[0m ok")).toBe("red ok");
    expect(sanitizeLine("\u001b]0;pwned\u0007title")).toBe("title");
    expect(sanitizeLine("a\u0000b\u0007c")).toBe("a␀b␇c");
    expect(sanitizeLine("a‮b")).toBe("a‹U+202E›b");
    expect(sanitizeLine("a\u009bb")).not.toContain("\u009b");
    expect(sanitizeLine("x\u0085y")).toBe("x�y");
    expect(sanitizeLine("tab\there")).toBe("tab    here");
  });

  it("renders a line with <script> and ANSI codes as text only", () => {
    const evil = "<script>alert(1)</script><img src=x onerror=alert(2)>\u001b[31m\u001b[2J‮";
    const entries: Entry[] = [
      lineEntry(1, { ts: "2026-12-09T10:00:00Z", stream: "stdout", text: evil }),
    ];
    const out = html(
      createElement(LogList, { entries, label: "Logs", follow: false, onFollow: () => {} }),
    );
    expect(out).not.toContain("<script");
    expect(out).not.toContain("<img");
    expect(out).toContain("&lt;script&gt;");
    expect(out).not.toContain("\u001b");
    expect(out).not.toContain("‮");
  });

  it("windows a long list: only the rows in view are rendered", () => {
    const lines: Entry[] = Array.from({ length: 5000 }, (_, i) =>
      lineEntry(i, { ts: "2026-12-09T10:00:00Z", stream: "stdout", text: `line ${i}` }),
    );
    const out = html(
      createElement(LogList, { entries: lines, label: "Logs", follow: false, onFollow: () => {} }),
    );
    expect((out.match(/class="l/g) ?? []).length).toBeLessThan(80);
    expect(out).toContain("line 0");
    expect(out).not.toContain("line 4999");
  });

  it("History shows no stream label and Live shows stderr", () => {
    const entries: Entry[] = [
      lineEntry(1, { ts: "2026-12-09T10:00:00Z", stream: "stderr", text: "boom" }),
    ];
    const live = html(
      createElement(LogList, {
        entries,
        label: "Live logs",
        showStream: true,
        follow: false,
        onFollow: () => {},
      }),
    );
    const hist = html(
      createElement(LogList, { entries, label: "Log history", follow: false, onFollow: () => {} }),
    );
    expect(live).toContain(">err<");
    expect(hist).not.toContain(">err<");
    expect(hist).not.toContain("stderr");
  });
});

describe("entries", () => {
  it("caps the list and keeps the newest", () => {
    const e = Array.from({ length: 12 }, (_, i) =>
      lineEntry(i, { ts: "2026-12-09T10:00:00Z", stream: "stdout", text: String(i) }),
    );
    const r = capEntries(e, 10);
    expect(r.dropped).toBe(2);
    expect(r.entries[0]?.id).toBe(2);
  });

  it("filters by stream in Live and keeps marks", () => {
    const e: Entry[] = [
      lineEntry(1, { ts: "2026-12-09T10:00:00Z", stream: "stdout", text: "a" }),
      lineEntry(2, { ts: "2026-12-09T10:00:01Z", stream: "stderr", text: "b" }),
      { id: 3, kind: "mark", ts: "2026-12-09T10:00:02Z", mark: "deploy", text: "x" },
    ];
    expect(filterStream(e, "stderr").map((x) => x.id)).toEqual([2, 3]);
    expect(filterStream(e, "all")).toHaveLength(3);
  });

  it("a history page (newest first) reads oldest first, with marks merged by time", () => {
    const out = pageToEntries(
      [
        { ts: "2026-12-09T10:00:03Z", stream: "", text: "c" },
        { ts: "2026-12-09T10:00:01Z", stream: "", text: "a" },
      ],
      [{ ts: "2026-12-09T10:00:02Z", kind: "deploy", deployment: "abc12345" }],
      ids(),
    );
    expect(out.map((x) => x.text)).toEqual(["a", "deployment abc12345 went live", "c"]);
  });

  it("a live batch gets a skipped marker, then lines and marks by time", () => {
    const out = batchEntries(
      {
        seq: 1,
        skipped: 7,
        lines: [{ ts: "2026-12-09T10:00:01Z", stream: "stdout", text: "x" }],
        marks: [{ ts: "2026-12-09T10:00:00Z", kind: "deploy", deployment: "abcd1234" }],
      },
      ids(),
    );
    expect(out.map((x) => x.text)).toEqual([
      "skipped 7 lines",
      "deployment abcd1234 went live",
      "x",
    ]);
  });

  it("downloads text, with the stream only when it is known", () => {
    const e = [lineEntry(1, { ts: "T", stream: "stderr", text: "hi" })];
    expect(downloadText(e, true)).toBe("T [stderr] hi\n");
    expect(downloadText(e, false)).toBe("T hi\n");
  });

  it("merges equal timestamps in order", () => {
    const out = mergeEntries(
      [
        { ts: "2026-12-09T10:00:00Z", stream: "", text: "1" },
        { ts: "2026-12-09T10:00:00Z", stream: "", text: "2" },
      ],
      undefined,
      ids(),
    );
    expect(out.map((x) => x.text)).toEqual(["1", "2"]);
  });
});

// ---- the logs panel ------------------------------------------------------------------------

describe("logs panel", () => {
  const app = { kind: "app", slug: "p", name: "reader" } as const;
  const db = { kind: "database", slug: "p", name: "main" } as const;

  it("a viewer sees the app's logs with the secrets notice", () => {
    const out = html(createElement(LogsPanel, { target: app, allowed: true, running: true }));
    expect(out).toContain("Live");
    expect(out).toContain("History");
    expect(out).toContain("modulo hides your env var values (4 characters or more)");
    expect(out).not.toContain("need");
  });

  it("a viewer sees a lock state for a database's logs", () => {
    const out = html(
      createElement(LogsPanel, {
        target: db,
        allowed: false,
        needs: "developer",
        dbKind: "postgres",
      }),
    );
    expect(out).toContain("Logs need the developer role");
    expect(out).not.toContain("Live");
    expect(out).not.toContain('role="log"');
  });

  it("says so when nothing is deployed yet", () => {
    const out = html(createElement(LogsPanel, { target: app, allowed: true, running: false }));
    expect(out).toContain("Nothing is running yet");
  });

  it("opens History at a window", () => {
    const w = aroundWindow("2026-12-09T10:00:00Z");
    const out = html(createElement(LogsPanel, { target: app, allowed: true, initialWindow: w }));
    expect(out).toContain('aria-pressed="true"');
    expect(out).toContain("Search these logs");
  });

  it("live view says the agent is offline only when the health answer says so", () => {
    const withHealth = (online: boolean | undefined) => {
      const qc = new QueryClient();
      if (online !== undefined) qc.setQueryData(["project", "p", "agent-health"], { online });
      return html(createElement(LogsPanel, { target: app, allowed: true, running: true }), qc);
    };
    expect(withHealth(false)).toContain("The agent is offline");
    expect(withHealth(true)).toContain("Waiting for lines…");
    expect(withHealth(true)).not.toContain("offline");
    expect(withHealth(undefined)).toContain("Waiting for lines…");
  });

  it("the waiting text follows the health answer and the quiet flag", () => {
    expect(liveWaitingText(false, false)).toBe("The agent is offline");
    expect(liveWaitingText(false, true)).toBe("The agent is offline");
    expect(liveWaitingText(true, false)).toBe("Waiting for lines…");
    expect(liveWaitingText(undefined, false)).toBe("Waiting for lines…");
    expect(liveWaitingText(true, true)).not.toContain("offline");
  });

  it("polls the agent only while waiting and the tab is visible", () => {
    expect(agentHealthRefetchMs(true, true)).toBe(AGENT_HEALTH_REFRESH_MS);
    expect(agentHealthRefetchMs(true, false)).toBe(false);
    expect(agentHealthRefetchMs(false, true)).toBe(false);
    expect(agentHealthRefetchMs(false, false)).toBe(false);
  });

  it("the notice names Postgres for a database", () => {
    expect(logsNotice("database", "postgres")).toContain(
      "Postgres logs the statements that fail, with their data",
    );
  });

  it("History sends no stream filter and the search only in the body", () => {
    const body = bodyOf({ range: "1h", window: null, search: "oops", cs: true });
    expect(body).toEqual({ range: "1h", search: "oops", case_sensitive: true });
    expect(Object.keys(body)).not.toContain("stream");
    expect(
      bodyOf({ range: null, window: { from: "a", to: "b" }, search: "", cs: true }, "c"),
    ).toEqual({
      from: "a",
      to: "b",
      cursor: "c",
    });
  });

  it("ignores a bad window from the URL", () => {
    expect(windowFromSearch("nope", "2026-12-09T10:00:00Z")).toBeNull();
    expect(windowFromSearch("2026-12-09T10:00:00Z", "2026-12-09T09:00:00Z")).toBeNull();
    expect(windowFromSearch("2026-01-01T00:00:00Z", "2026-12-09T00:00:00Z")).toBeNull();
    expect(windowFromSearch("2026-12-09T09:58:00Z", "2026-12-09T10:00:30Z")).not.toBeNull();
  });
});

// ---- the live tail --------------------------------------------------------------------------

type Listener = (e: MessageEvent) => void;
class FakeES {
  readyState = 1;
  onopen: ((e: Event) => void) | null = null;
  onerror: ((e: Event) => void) | null = null;
  closed = false;
  private l = new Map<string, Listener>();
  constructor(readonly url: string) {}
  addEventListener(t: string, fn: Listener) {
    this.l.set(t, fn);
  }
  close() {
    this.closed = true;
    this.readyState = 2;
  }
  emit(type: string, data: unknown) {
    this.l.get(type)?.({ data: JSON.stringify(data) } as MessageEvent);
  }
}

function harness(opts: { postStatus?: number; postBody?: unknown } = {}) {
  const calls: { method: string; url: string }[] = [];
  const sources: FakeES[] = [];
  const timers: { fn: () => void; ms: number }[] = [];
  const states: TailState[] = [];
  const batches: number[] = [];
  let gaps = 0;
  let n = 0;
  const fetchFn = vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    calls.push({ method, url });
    if (method === "POST") {
      const status = opts.postStatus ?? 201;
      const body = opts.postBody ?? { id: `t${++n}` };
      return new Response(JSON.stringify(body), { status });
    }
    return new Response("{}", { status: 200 });
  });
  const session = new TailSession(
    "/api/projects/p/apps/a",
    {
      onBatch: (b) => batches.push(b.seq),
      onGap: () => gaps++,
      onState: (s) => states.push(s),
    },
    {
      fetch: fetchFn as unknown as typeof fetch,
      eventSource: (u) => {
        const s = new FakeES(u);
        sources.push(s);
        return s as never;
      },
      setTimer: (fn, ms) => {
        timers.push({ fn, ms });
        return timers.length;
      },
      clearTimer: () => {},
      backoff: [10, 20],
    },
  );
  const tick = () => new Promise((r) => setTimeout(r, 0));
  return { session, calls, sources, timers, states, batches, tick, gapCount: () => gaps };
}

describe("live tail", () => {
  it("opens a tail, streams batches, ignores a replayed seq, and DELETEs on stop", async () => {
    const h = harness();
    h.session.start();
    await h.tick();
    expect(h.calls[0]).toEqual({ method: "POST", url: "/api/projects/p/apps/a/logs/tail" });
    expect(h.sources[0]?.url).toBe("/api/projects/p/apps/a/logs/tail/t1/stream");
    h.sources[0]?.emit("batch", { seq: 0, lines: [] });
    h.sources[0]?.emit("batch", { seq: 1, lines: [] });
    h.sources[0]?.emit("batch", { seq: 1, lines: [] });
    expect(h.batches).toEqual([0, 1]);
    h.session.stop();
    expect(h.sources[0]?.closed).toBe(true);
    await h.tick();
    expect(h.calls.at(-1)).toEqual({
      method: "DELETE",
      url: "/api/projects/p/apps/a/logs/tail/t1",
    });
  });

  it("reconnects with backoff and a history gap after `gone`", async () => {
    const h = harness();
    h.session.start();
    await h.tick();
    h.sources[0]?.emit("gone", { reason: "key_lost" });
    expect(h.gapCount()).toBe(1);
    expect(h.states.at(-1)).toEqual({ status: "reconnecting" });
    expect(h.timers[0]?.ms).toBe(10);
    h.timers[0]?.fn();
    await h.tick();
    expect(h.sources).toHaveLength(2);
    expect(h.calls.filter((c) => c.method === "POST")).toHaveLength(2);
    // the lost tail is released
    expect(h.calls.some((c) => c.method === "DELETE" && c.url.endsWith("/tail/t1"))).toBe(true);
  });

  it("restarts after agent_restart with a gap marker", async () => {
    const h = harness();
    h.session.start();
    await h.tick();
    h.sources[0]?.emit("end", { reason: "agent_restart" });
    expect(h.gapCount()).toBe(1);
    expect(h.timers).toHaveLength(1);
  });

  for (const reason of ["forbidden", "blocked", "signed_out"]) {
    it(`stops for good after end ${reason}`, async () => {
      const h = harness();
      h.session.start();
      await h.tick();
      h.sources[0]?.emit("end", { reason });
      expect(h.states.at(-1)).toEqual({ status: "stopped", reason });
      expect(h.timers).toHaveLength(0);
      expect(h.sources).toHaveLength(1);
      expect(h.sources[0]?.closed).toBe(true);
    });
  }

  it("the 30 minute limit stops the tail and can be resumed by hand", async () => {
    const h = harness();
    h.session.start();
    await h.tick();
    h.sources[0]?.emit("end", { reason: "expired" });
    expect(h.states.at(-1)).toEqual({ status: "stopped", reason: "expired" });
    expect(h.timers).toHaveLength(0);
  });

  it("a 429 on start says which limit", async () => {
    const h = harness({ postStatus: 429, postBody: { error: "tail_limit" } });
    h.session.start();
    await h.tick();
    expect(h.states.at(-1)).toEqual({ status: "stopped", reason: "tail_limit" });
    expect(h.sources).toHaveLength(0);
  });

  it("a stream the server refused is asked why, and a 429 is named", async () => {
    const h = harness();
    const f = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (method === "POST") return new Response(JSON.stringify({ id: "t1" }), { status: 201 });
      if (url.endsWith("/stream")) {
        return new Response(JSON.stringify({ error: "too_many_streams" }), { status: 429 });
      }
      return new Response("{}", { status: 200 });
    });
    const states: TailState[] = [];
    const sources: FakeES[] = [];
    const s = new TailSession(
      "/b",
      { onBatch: () => {}, onGap: () => {}, onState: (x) => states.push(x) },
      {
        fetch: f as unknown as typeof fetch,
        eventSource: (u) => {
          const e = new FakeES(u);
          sources.push(e);
          return e as never;
        },
      },
    );
    s.start();
    await h.tick();
    sources[0]?.close();
    sources[0]?.onerror?.(new Event("error"));
    await h.tick();
    await h.tick();
    expect(states.at(-1)).toEqual({ status: "stopped", reason: "too_many_streams" });
  });

  it("stopping while the POST is in flight ends the tail that was just made", async () => {
    const h = harness();
    h.session.start();
    h.session.stop();
    await h.tick();
    expect(h.sources).toHaveLength(0);
    expect(h.calls.some((c) => c.method === "DELETE" && c.url.endsWith("/tail/t1"))).toBe(true);
  });

  it("gives up after repeated losses", async () => {
    const h = harness();
    h.session.start();
    await h.tick();
    for (let i = 0; i < 6; i++) {
      h.sources.at(-1)?.emit("gone", { reason: "key_lost" });
      h.timers.at(-1)?.fn();
      await h.tick();
    }
    expect(h.states.at(-1)).toEqual({ status: "stopped", reason: "failed" });
  });

  it("each stop has a plain message", () => {
    expect(stopMessage("expired")).toContain("30 minutes");
    expect(stopMessage("tail_limit")).toContain("Too many live views");
    expect(stopMessage("rate_limited")).toContain("too fast");
    expect(stopMessage("too_many_open")).toContain("cancel");
    expect(stopMessage("too_many_streams")).toContain("Too many live views");
    expect(stopMessage("forbidden")).toContain("role");
    expect(stopMessage("blocked")).toContain("removed");
    expect(stopMessage("signed_out")).toContain("Sign in");
    expect(stopMessage("weird_code")).not.toContain("weird_code");
  });
});

// ---- queries (a result is delivered once) ----------------------------------------------------

describe("query transport", () => {
  const json = (status: number, body: unknown) =>
    new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
  const noSleep = async () => {};

  it("returns a 200 straight away", async () => {
    const f = vi.fn(async () => json(200, { lines: [] }));
    const r = await runObsQuery<{ lines: unknown[] }>("/b", "logs", { range: "1h" }, undefined, {
      fetch: f as unknown as typeof fetch,
      sleep: noSleep,
    });
    expect(r.lines).toEqual([]);
    expect(f).toHaveBeenCalledTimes(1);
  });

  it("polls a 202 until the answer, once", async () => {
    const seen: string[] = [];
    const f = vi.fn(async (url: string, init?: RequestInit) => {
      seen.push(`${init?.method ?? "GET"} ${url}`);
      if (init?.method === "POST") return json(202, { id: "q1", status: "queued" });
      return seen.length < 4
        ? json(202, { id: "q1", status: "running" })
        : json(200, { lines: [1] });
    });
    const pending: string[] = [];
    const r = await runObsQuery<{ lines: number[] }>("/b", "logs", {}, undefined, {
      fetch: f as unknown as typeof fetch,
      sleep: noSleep,
      onPending: (s) => pending.push(s),
    });
    expect(r.lines).toEqual([1]);
    expect(seen).toEqual([
      "POST /b/logs/query",
      "GET /b/logs/query/q1",
      "GET /b/logs/query/q1",
      "GET /b/logs/query/q1",
    ]);
    expect(pending[0]).toBe("queued");
    expect(pending).toContain("running");
  });

  it("DELETEs the request when the person leaves", async () => {
    const ctl = new AbortController();
    const seen: string[] = [];
    const f = vi.fn(async (url: string, init?: RequestInit) => {
      seen.push(`${init?.method ?? "GET"} ${url}`);
      if (init?.method === "POST") return json(202, { id: "q1", status: "queued" });
      return json(200, {});
    });
    const p = runObsQuery("/b", "logs", {}, ctl.signal, {
      fetch: f as unknown as typeof fetch,
      sleep: async () => {
        ctl.abort();
        throw new DOMException("aborted", "AbortError");
      },
    });
    await expect(p).rejects.toThrow();
    expect(seen).toContain("DELETE /b/logs/query/q1");
  });

  it("has its own message for every error code the agent can send", async () => {
    const contracts = (await import("../src/shared/contracts")) as Record<string, unknown>;
    const codes = Object.entries(contracts)
      .filter(([k, v]) => k.startsWith("ObsErr") && typeof v === "string")
      .map(([, v]) => v as string);
    expect(codes.length).toBeGreaterThan(10);
    for (const code of codes) {
      expect(obsErrorMessage(new ObsError(code)), code).not.toBe(
        "Something went wrong. Try again.",
      );
    }
  });

  it("names the 429 codes and turns an expired answer into one message", async () => {
    for (const code of ["tail_limit", "rate_limited", "too_many_open", "too_many_streams"]) {
      const f = vi.fn(async () => json(429, { error: code }));
      const err = await runObsQuery("/b", "logs", {}, undefined, {
        fetch: f as unknown as typeof fetch,
      }).catch((e) => e);
      expect(err).toBeInstanceOf(ObsError);
      expect((err as ObsError).code).toBe(code);
      expect(obsErrorMessage(err)).not.toBe("Something went wrong. Try again.");
    }
    const f = vi.fn(async (_u: string, init?: RequestInit) =>
      init?.method === "POST"
        ? json(202, { id: "q", status: "queued" })
        : json(404, { error: "not_found" }),
    );
    const err = await runObsQuery("/b", "logs", {}, undefined, {
      fetch: f as unknown as typeof fetch,
      sleep: noSleep,
    }).catch((e) => e);
    expect((err as ObsError).code).toBe("gone");
    expect(obsErrorMessage(err)).toContain("expired");
  });

  it("maps a 422 to its fixed code", async () => {
    const f = vi.fn(async () => json(422, { error: "backend_unavailable" }));
    const err = await runObsQuery("/b", "metrics", {}, undefined, {
      fetch: f as unknown as typeof fetch,
    }).catch((e) => e);
    expect(obsErrorMessage(err)).toContain("isn't answering");
  });
});

// ---- metrics ----------------------------------------------------------------------------------

const T0 = 1_765_000_000;
const series = (points: (number | null)[], extra: Record<string, unknown> = {}) => ({
  name: "cpu",
  unit: "cores",
  points: points as never,
  ...extra,
});

describe("metric graphs", () => {
  it("breaks the line at a gap and marks it, never drawing zero", () => {
    const pts = [0.1, 0.2, null, null, 0.3, 0.4];
    expect(runs(pts)).toEqual([
      [0, 1],
      [4, 5],
    ]);
    expect(gaps(pts)).toEqual([[2, 3]]);
    expect(
      paths(
        pts,
        (i) => i * 10,
        (v) => v * 100,
      ),
    ).toHaveLength(2);
    const out = html(
      createElement(MetricChart, {
        title: "CPU",
        series: [series(pts, { now: 0.4, peak: 0.4 })],
        start: T0,
        step: 30,
      }),
    );
    expect(out).toContain("data-gap");
    expect(out).toContain("No data");
    expect((out.match(/class="mc-line"/g) ?? []).length).toBe(2);
  });

  it("treats undefined like null", () => {
    expect(gaps([1, undefined, 2])).toEqual([[1, 1]]);
  });

  it("a lone sample is still drawn", () => {
    expect(
      paths(
        [null, 1, null],
        (i) => i,
        (v) => v,
      ),
    ).toHaveLength(1);
  });

  it("shows units: percent of a core, bytes, bytes per second, and the limit", () => {
    expect(fmtCpu(0.032)).toBe("3.2%");
    expect(fmtCpu(0.5)).toBe("50%");
    expect(fmtCoresLimit(0.5)).toBe("0.5 cores");
    expect(fmtCoresLimit(1)).toBe("1 core");
    expect(fmtBytes(142 * 1024 * 1024)).toBe("142 MB");
    expect(fmtBytes(512)).toBe("512 B");
    expect(fmtRate(1.2 * 1024 * 1024)).toBe("1.2 MB/s");
    const out = html(
      createElement(MetricChart, {
        title: "Memory",
        series: [
          {
            name: "memory",
            unit: "bytes",
            points: [1, 2, 3].map((n) => n * 100 * 1024 * 1024),
            now: 300 * 1024 * 1024,
            peak: 300 * 1024 * 1024,
            limit: 512 * 1024 * 1024,
          },
        ],
        start: T0,
        step: 300,
      }),
    );
    expect(out).toContain("300 MB");
    expect(out).toContain("limit 512 MB");
    expect(out).toContain("mc-limit");
  });

  it("leaves a far-away limit off the scale but still names it", () => {
    expect(scaleTop(10, 1000).limitOn).toBe(false);
    expect(scaleTop(10, 20).limitOn).toBe(true);
    expect(niceMax(0.032)).toBe(0.05);
    const out = html(
      createElement(MetricChart, {
        title: "CPU",
        series: [series([0.01, 0.02], { limit: 4, now: 0.02, peak: 0.02 })],
        start: T0,
        step: 30,
      }),
    );
    expect(out).toContain("off the scale");
    expect(out).not.toContain("mc-limit");
  });

  it("deployment and crash markers are buttons that act", () => {
    const marks = [
      { ts: new Date((T0 + 60) * 1000).toISOString(), kind: "deploy", deployment: "abcd1234" },
      { ts: new Date((T0 + 120) * 1000).toISOString(), kind: "crash" },
      { ts: new Date((T0 + 9999) * 1000).toISOString(), kind: "crash" }, // outside the range
    ];
    const open = vi.fn();
    const crash = vi.fn();
    const out = html(
      createElement(MetricChart, {
        title: "CPU",
        series: [series([0.1, 0.2, 0.3, 0.2, 0.1])],
        start: T0,
        step: 60,
        marks,
        deploymentFor: (s) => findDeployment(s, ["0000-aaaa-abcd1234"]),
        onOpenDeployment: open,
        onCrash: crash,
      }),
    );
    expect((out.match(/<button/g) ?? []).length).toBe(2);
    expect(out).toContain("Open it.");
    expect(out).toContain("Show it in the crash list.");
    // what a click does
    const dep = (s: string | undefined) => findDeployment(s, ["0000-aaaa-abcd1234"]);
    expect(markerAction(marks[0] as never, dep)).toEqual({
      type: "deployment",
      id: "0000-aaaa-abcd1234",
    });
    expect(markerAction(marks[1] as never, dep)).toEqual({ type: "crash", ts: T0 + 120 });
    expect(markerAction({ ...marks[0], deployment: "ffffffff" } as never, dep)).toBeNull();
  });

  it("a marker for a deployment that is no longer listed is not a button", () => {
    const out = html(
      createElement(MetricChart, {
        title: "CPU",
        series: [series([0.1, 0.2, 0.3])],
        start: T0,
        step: 60,
        marks: [
          { ts: new Date((T0 + 60) * 1000).toISOString(), kind: "deploy", deployment: "zzzzzzzz" },
        ],
        deploymentFor: () => undefined,
        onOpenDeployment: () => {},
      }),
    );
    expect(out).not.toContain("<button");
    expect(out).toContain("Deployment at");
  });

  it("refresh stops while the tab is hidden", () => {
    expect(metricsRefetchMs(true)).toBe(30_000);
    expect(metricsRefetchMs(false)).toBe(false);
  });

  const data: ObsMetricsResult = {
    start: T0,
    step: 60,
    series: [
      series([0.01, 0.03, null, 0.02], { now: 0.02, peak: 0.03, limit: 0.5 }),
      {
        name: "memory",
        unit: "bytes",
        points: [1e8, 1.2e8, 1.1e8, 1.3e8],
        now: 1.3e8,
        peak: 1.3e8,
        limit: 5.12e8,
      },
      { name: "net_in", unit: "bytes_per_second", points: [100, 200, 300, 400], now: 400 },
      { name: "net_out", unit: "bytes_per_second", points: [10, 20, null, 40] as never, now: 40 },
    ],
  };

  it("draws CPU, memory and network cards", () => {
    const out = html(createElement(MetricsView, { data }));
    expect(out).toContain("<h3>CPU</h3>");
    expect(out).toContain("<h3>Memory</h3>");
    expect(out).toContain("<h3>Network</h3>");
    expect(out).toContain("in");
    expect(out).toContain("out");
  });

  it("the overview cards show now values with a sparkline", () => {
    const out = html(
      createElement(StatCardsView, { data, wrap: (c: ReactNode) => createElement("div", null, c) }),
    );
    expect(out).toContain("CPU");
    expect(out).toContain("2.0%");
    expect(out).toContain("of 0.5 cores");
    expect(out).toContain("of 488 MB");
    expect(out).toContain("<svg");
  });
});

// ---- crashes ----------------------------------------------------------------------------------

describe("crashes", () => {
  const NOW = Date.parse("2026-12-09T12:00:00Z");
  const row = (over: Partial<CrashRow>): CrashRow => ({
    id: 1,
    kind: "exit",
    exitCode: 1,
    oomKilled: false,
    restartCount: 0,
    uptimeSeconds: 3600,
    occurredAt: "2026-12-09T10:00:00.000Z",
    deploymentId: "11111111-2222-3333-4444-555555555555",
    lastLines: "boom\n\u001b[31mfatal\u001b[0m <b>x</b>",
    ...over,
  });
  const logs = vi.fn((w: { from: string; to: string }, c: ReactNode) =>
    createElement("a", { "data-from": w.from, "data-to": w.to }, c),
  );
  const links = {
    logs: logs as never,
    deployment: (id: string, c: ReactNode) => createElement("a", { "data-dep": id }, c),
  };

  it("each kind has its own label", () => {
    expect(crashLabel({ kind: "exit", exitCode: 137, restartCount: 0 })).toBe("Exit code 137");
    expect(crashLabel({ kind: "oom", exitCode: 137, restartCount: 0 })).toBe("Out of memory");
    expect(crashLabel({ kind: "restart_loop", exitCode: null, restartCount: 10 })).toBe(
      "Restart loop (10 restarts)",
    );
    expect(crashLabel({ kind: "missed", exitCode: null, restartCount: 2 })).toContain(
      "wasn't watching",
    );
    const out = html(
      createElement(CrashRows, {
        crashes: [
          row({ id: 1 }),
          row({ id: 2, kind: "oom", exitCode: 137, oomKilled: true }),
          row({ id: 3, kind: "restart_loop", restartCount: 10 }),
          row({ id: 4, kind: "missed" }),
        ],
        canLines: true,
        links,
        now: NOW,
      }),
    );
    expect(out).toContain("Exit code 1");
    expect(out).toContain("Out of memory");
    expect(out).toContain("Restart loop (10 restarts)");
    expect(out).toContain("wasn&#x27;t watching");
    expect(out).toContain("ran 1.0 h");
    expect(out).toContain('data-dep="11111111-2222-3333-4444-555555555555"');
  });

  it('"Show logs around this time" opens History from 2 minutes before to 30 seconds after', () => {
    const w = aroundWindow("2026-12-09T10:00:00.000Z");
    expect(w).toEqual({ from: "2026-12-09T09:58:00.000Z", to: "2026-12-09T10:00:30.000Z" });
    logs.mockClear();
    const out = html(
      createElement(CrashRows, { crashes: [row({})], canLines: true, links, now: NOW }),
    );
    expect(logs).toHaveBeenCalledWith(w, "Show logs around this time");
    expect(out).toContain('data-from="2026-12-09T09:58:00.000Z"');
    expect(out).toContain('data-to="2026-12-09T10:00:30.000Z"');
    expect(windowFromSearch(w?.from, w?.to)).toEqual(w);
  });

  it("a viewer sees an app's last lines, and not a database's", () => {
    // `canLines` is what the screen derives from logs.view (app) or database.logs (database).
    const withLines = html(
      createElement(CrashRows, { crashes: [row({})], canLines: true, links, now: NOW }),
    );
    expect(withLines).toContain("Show last lines");
    expect(withLines).toContain("Show logs around this time");
    const without = html(
      createElement(CrashRows, {
        crashes: [row({ lastLines: undefined })],
        canLines: false,
        links,
        now: NOW,
      }),
    );
    expect(without).not.toContain("Show last lines");
    expect(without).not.toContain("Show logs around this time");
    expect(without).not.toContain("boom");
    expect(without).toContain("Exit code 1"); // the facts stay
  });

  it("last lines older than 30 days say they are kept 30 days", () => {
    const out = html(
      createElement(CrashRows, {
        crashes: [row({ occurredAt: "2026-10-01T10:00:00.000Z", lastLines: null })],
        canLines: true,
        links,
        now: NOW,
      }),
    );
    expect(out).toContain("kept 30 days");
    expect(out).not.toContain("Show last lines");
  });

  it("finds the crash a marker points to and counts the last 24 hours", () => {
    const rows = [
      row({ id: 5, occurredAt: "2026-12-09T11:00:00Z" }),
      row({ id: 4, occurredAt: "2026-12-08T09:00:00Z" }),
    ];
    expect(nearestCrash(rows, Date.parse("2026-12-09T11:00:20Z") / 1000)?.id).toBe(5);
    expect(nearestCrash([], 1)).toBeNull();
    expect(crashesIn24h(rows, NOW)).toBe(1);
  });

  it("the overview card shows the last crash and the 24 hour count", () => {
    const out = html(
      createElement(CrashCardView, {
        crashes: [row({ occurredAt: "2026-12-09T11:00:00Z" })],
        now: NOW,
      }),
    );
    expect(out).toContain("Crashes");
    expect(out).toContain("Exit code 1");
    expect(out).toContain("1 crash");
    const none = html(createElement(CrashCardView, { crashes: [], now: NOW }));
    expect(none).toContain("No crashes recorded");
  });

  it("matches a deployment's short id to a full id", () => {
    expect(findDeployment("abcd1234", ["x-abcd1234", "y"])).toBe("x-abcd1234");
    expect(findDeployment(undefined, ["x"])).toBeUndefined();
  });
});
