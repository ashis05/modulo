import type { ObsLogsResult } from "@shared/contracts";
import { LOG_RANGES, type LogRange, SEARCH_MAX_CHARS, validSearch } from "@shared/obs";
import { IconArrowUp, IconDownload, IconSearch } from "@tabler/icons-react";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  downloadText,
  type Entry,
  longTime,
  MAX_HISTORY_ENTRIES,
  type ObsTarget,
  obsBase,
  obsErrorMessage,
  pageToEntries,
  windowLabel,
} from "../../lib/obs";
import { runObsQuery } from "../../lib/obsRequest";
import { useAgentOnline } from "../../lib/queries";
import { Select } from "../Select";
import { Banner, Btn, ico, TextInput } from "../ui";
import { LogList } from "./LogList";
import { saveText } from "./saveText";

const RANGE_LABEL: Record<LogRange, string> = {
  "15m": "Last 15 minutes",
  "1h": "Last hour",
  "6h": "Last 6 hours",
  "24h": "Last 24 hours",
  "7d": "Last 7 days",
  "30d": "Last 30 days",
};

export type Window = { from: string; to: string };

// What one search asks for. The text lives in React state only: never in the URL,
// storage or a log.
type Params = { range: LogRange | null; window: Window | null; search: string; cs: boolean };

export const bodyOf = (p: Params, cursor?: string): Record<string, unknown> => ({
  ...(p.window ? { from: p.window.from, to: p.window.to } : { range: p.range }),
  ...(p.search ? { search: p.search } : {}),
  ...(p.search && p.cs ? { case_sensitive: true } : {}),
  ...(cursor ? { cursor } : {}),
});

type View = {
  phase: "loading" | "ready" | "error";
  entries: Entry[];
  cursor: string;
  scanLimited: boolean;
  scannedTo: string;
  behind: number;
  noContainer: boolean;
  capped: boolean;
  error: unknown;
  older: boolean; // the current request is a "load older"
};

const FRESH: View = {
  phase: "loading",
  entries: [],
  cursor: "",
  scanLimited: false,
  scannedTo: "",
  behind: 0,
  noContainer: false,
  capped: false,
  error: null,
  older: false,
};

export function HistoryLogs({
  target,
  filename,
  initialWindow,
}: {
  target: ObsTarget;
  filename: string;
  initialWindow?: Window | null;
}) {
  const [params, setParams] = useState<Params>({
    range: initialWindow ? null : "1h",
    window: initialWindow ?? null,
    search: "",
    cs: false,
  });
  const [text, setText] = useState("");
  const [bad, setBad] = useState(false);
  const [view, setView] = useState<View>(FRESH);
  const [offline, setOffline] = useState(false);
  const online = useAgentOnline(target.slug, offline);
  const ctl = useRef<AbortController | null>(null);
  const ids = useRef(0);
  const pending = useRef<"queued" | "running" | null>(null);
  const [follow, setFollow] = useState(true);
  const onFollow = useCallback((v: boolean) => setFollow(v), []);

  const run = useCallback(
    (p: Params, cursor?: string, prev?: Entry[]) => {
      ctl.current?.abort();
      const c = new AbortController();
      ctl.current = c;
      pending.current = null;
      setOffline(false);
      setView((v) => (cursor ? { ...v, phase: "loading", older: true } : { ...FRESH }));
      const timer = setTimeout(() => {
        if (pending.current === "queued") setOffline(true);
      }, 12_000);
      runObsQuery<ObsLogsResult>(obsBase(target), "logs", bodyOf(p, cursor), c.signal, {
        onPending: (s) => {
          pending.current = s;
          if (s === "running") setOffline(false);
        },
      })
        .then((r) => {
          if (c.signal.aborted) return;
          const page = pageToEntries(r.lines ?? [], r.marks, () => ids.current++);
          const kept = prev ? [...page, ...prev] : page;
          // Another page could pass the cap: stop offering older lines instead of dropping any.
          const capped = kept.length > MAX_HISTORY_ENTRIES - 600 && !!r.cursor;
          setOffline(false);
          setView({
            phase: "ready",
            entries: kept,
            cursor: capped ? "" : (r.cursor ?? ""),
            scanLimited: !!r.scan_limited,
            scannedTo: r.scanned_to ?? "",
            behind: r.behind_seconds ?? 0,
            noContainer: !!r.no_container,
            capped,
            error: null,
            older: false,
          });
        })
        .catch((error) => {
          if (c.signal.aborted || (error instanceof DOMException && error.name === "AbortError")) {
            return;
          }
          setView((v) => ({ ...v, phase: "error", error, older: false }));
        })
        .finally(() => clearTimeout(timer));
    },
    [target],
  );

  // The first load; after that, only the person's actions run a search.
  const first = useRef(params);
  useEffect(() => {
    run(first.current);
    return () => ctl.current?.abort();
  }, [run]);

  const apply = (next: Params) => {
    setParams(next);
    setFollow(true);
    run(next);
  };

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    const s = text.trim() === "" ? "" : text;
    if (s !== "" && !validSearch(s)) return setBad(true);
    setBad(false);
    apply({ ...params, search: s });
  };

  const rangeValue = params.window ? "window" : (params.range ?? "1h");
  const withDate = params.window
    ? Date.parse(params.window.to) - Date.parse(params.window.from) > 86_400_000
    : params.range === "24h" || params.range === "7d" || params.range === "30d";
  const searching = params.search !== "";
  const loadingFirst = view.phase === "loading" && !view.older;

  return (
    <div className="obs-logv">
      <form className="obs-bar" onSubmit={submit} aria-label="Search logs">
        <TextInput
          className="grow"
          icon={<IconSearch {...ico} />}
          aria-label="Search these logs"
          placeholder="Search these logs"
          value={text}
          maxLength={SEARCH_MAX_CHARS}
          autoComplete="off"
          spellCheck={false}
          error={bad}
          onChange={(e) => {
            setText(e.target.value);
            setBad(false);
          }}
        />
        <button
          type="button"
          className="obs-toggle"
          aria-pressed={params.cs}
          aria-label="Match case"
          title="Match case"
          onClick={() => setParams((p) => ({ ...p, cs: !p.cs }))}
        >
          Aa
        </button>
        <Btn type="submit" size="sm">
          Search
        </Btn>
        <div className="sel">
          <Select
            label="Time range"
            value={rangeValue}
            onValueChange={(v) => {
              if (v === "window" || !(LOG_RANGES as readonly string[]).includes(v)) return;
              apply({ ...params, range: v as LogRange, window: null });
            }}
            options={[
              ...(params.window
                ? [{ value: "window", label: windowLabel(params.window.from, params.window.to) }]
                : []),
              ...LOG_RANGES.map((r) => ({ value: r, label: RANGE_LABEL[r] })),
            ]}
          />
        </div>
        <span className="sp" />
        <Btn
          size="sm"
          kind="ghost"
          type="button"
          icon={<IconDownload {...ico} />}
          aria-label="Download these lines as text"
          disabled={view.entries.length === 0}
          onClick={() => saveText(`${filename}-history.txt`, downloadText(view.entries, false))}
        >
          <span className="hide-m">Download</span>
        </Btn>
      </form>
      {bad && (
        <p className="obs-bad" role="alert">
          Search can't be empty or contain control characters, and is at most {SEARCH_MAX_CHARS}{" "}
          characters.
        </p>
      )}
      {offline && (
        <div className="obs-pad">
          <Banner tone="bad">
            <b>{online === false ? "The agent is offline." : "The agent isn't answering."}</b>{" "}
            History loads when it's back. You can wait or cancel by changing the range.
          </Banner>
        </div>
      )}
      {view.phase === "error" && (
        <div className="obs-pad">
          <Banner
            tone="bad"
            acts={
              <Btn size="sm" onClick={() => run(params, view.cursor || undefined, view.entries)}>
                Try again
              </Btn>
            }
          >
            <b>History unavailable.</b> {obsErrorMessage(view.error)}
          </Banner>
        </div>
      )}
      {loadingFirst && (
        <div className="obs-pad-l" aria-busy="true">
          <span className="ap-sk w-full" />
          <span className="ap-sk w-4/5 mt-2" />
          <span className="ap-sk w-11/12 mt-2" />
        </div>
      )}
      {view.phase !== "loading" || view.older ? (
        view.entries.length === 0 && view.phase === "ready" ? (
          <div className="ol-empty" role="status">
            {view.noContainer
              ? target.kind === "app"
                ? "No deployment has run in this range."
                : "This database hasn't run in this range."
              : searching
                ? "No matches in this range."
                : "No lines in this range."}
          </div>
        ) : view.entries.length > 0 ? (
          <>
            {(view.cursor || view.capped) && (
              <div className="obs-foot obs-foot-top">
                {view.scanLimited && view.scannedTo && (
                  <span>Searched back to {longTime(view.scannedTo)}.</span>
                )}
                {view.cursor && (
                  <Btn
                    size="sm"
                    icon={<IconArrowUp {...ico} />}
                    loading={view.older}
                    onClick={() => run(params, view.cursor, view.entries)}
                  >
                    {view.scanLimited ? "Continue searching" : "Load older"}
                  </Btn>
                )}
                {view.capped && (
                  <span>
                    Showing {MAX_HISTORY_ENTRIES.toLocaleString("en-US")} lines. Narrow the range or
                    the search to see more.
                  </span>
                )}
              </div>
            )}
            <LogList
              entries={view.entries}
              label="Log history"
              withDate={withDate}
              follow={follow && !view.older}
              onFollow={onFollow}
            />
            <div className="obs-foot">
              <span role="status">
                {view.entries.filter((e) => e.kind === "line").length.toLocaleString("en-US")}{" "}
                {searching ? "matching lines" : "lines"}
                {view.behind > 0 &&
                  `, up to ${view.behind} ${view.behind === 1 ? "second" : "seconds"} behind`}
              </span>
              {!view.cursor && !view.capped && !view.scanLimited && (
                <span>Start of this range.</span>
              )}
            </div>
          </>
        ) : null
      ) : null}
    </div>
  );
}
