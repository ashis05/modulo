import { IconArrowDown } from "@tabler/icons-react";
import { useEffect, useRef, useState } from "react";
import { cx, ico } from "./ui";

// Build statuses use the status shapes from the design system, so colour is
// never the only signal.
const SHAPE: Record<string, { cls: string; label: string }> = {
  queued: { cls: "queued", label: "Queued" },
  running: { cls: "building", label: "Building" },
  succeeded: { cls: "ready", label: "Succeeded" },
  failed: { cls: "failed", label: "Failed" },
  timed_out: { cls: "failed", label: "Timed out" },
  cancelled: { cls: "cancelled", label: "Cancelled" },
};

export function BuildStatus({
  status,
  pill,
  stopping,
}: {
  status: string | null | undefined;
  pill?: boolean;
  /** A stop was asked for and the build has not ended yet. */
  stopping?: boolean;
}) {
  if (!status) return <span className="faint sm">No builds yet</span>;
  const live = status === "queued" || status === "running";
  const s =
    stopping && live
      ? { cls: "building", label: "Stopping" }
      : (SHAPE[status] ?? { cls: "queued", label: status });
  return (
    <span className={cx("st", s.cls, pill && "pill")}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

export const shortSha = (sha: string | null) => (sha ? sha.slice(0, 7) : "latest");

// A finished span only: "—" when either end is unknown (no start, or not finished), so a missing
// timestamp never turns into a made-up number.
export function spanLabel(start: string | Date | null, end: string | Date | null): string {
  if (!start || !end) return "—";
  const ms = new Date(end).getTime() - new Date(start).getTime();
  return Number.isNaN(ms) || ms < 0 ? "—" : duration(start, end);
}

export function duration(start: string | Date | null, end: string | Date | null): string {
  if (!start) return "";
  const secs = Math.max(
    0,
    Math.round(((end ? new Date(end) : new Date()).getTime() - new Date(start).getTime()) / 1000),
  );
  const m = Math.floor(secs / 60);
  return m > 0 ? `${m}m ${String(secs % 60).padStart(2, "0")}s` : `${secs}s`;
}

const MODE: Record<string, string> = { dockerfile: "Dockerfile", railpack: "Railpack" };
export const modeLabel = (mode: string | null) => (mode ? (MODE[mode] ?? mode) : "");

// ---------------------------------------------------------------------------------------------
// The build and deploy log. Lines arrive over Server-Sent Events and are rendered as
// text nodes (React escapes them), never as HTML. The browser reconnects by itself and sends
// Last-Event-ID, so the stream resumes where it stopped. Opaque, mono, on --bg-0.

export type LogLine = { seq: number; ts: string; line: string };
export type LogEnd = { status: string; error: string | null };

export function useLogStream(url: string, onEnd: () => void) {
  const [lines, setLines] = useState<LogLine[]>([]);
  const [ended, setEnded] = useState<LogEnd | null>(null);
  const [failed, setFailed] = useState(false);
  const lastSeq = useRef(-1);

  useEffect(() => {
    setLines([]);
    setEnded(null);
    setFailed(false);
    lastSeq.current = -1;
    const es = new EventSource(url);
    let queue: LogLine[] = [];
    let frame = 0;
    const flush = () => {
      frame = 0;
      const batch = queue;
      queue = [];
      if (batch.length) setLines((prev) => prev.concat(batch));
    };
    es.onmessage = (e) => {
      setFailed(false);
      const l = JSON.parse(e.data) as LogLine;
      if (l.seq <= lastSeq.current) return;
      lastSeq.current = l.seq;
      queue.push(l);
      if (!frame) frame = requestAnimationFrame(flush);
    };
    es.addEventListener("end", (e) => {
      flush();
      setEnded(JSON.parse((e as MessageEvent).data));
      es.close();
      onEnd();
    });
    // CLOSED means the server refused (404, 503); otherwise it's reconnecting.
    es.onerror = () => setFailed(es.readyState === EventSource.CLOSED);
    return () => {
      es.close();
      if (frame) cancelAnimationFrame(frame);
    };
  }, [url, onEnd]);

  return { lines, ended, failed };
}

const clock = (ts: string) => {
  const d = new Date(ts);
  return Number.isNaN(d.getTime()) ? "" : d.toTimeString().slice(0, 8);
};

/** A step of the log that can be folded: from a line matching `start` to one matching `end`. */
export type LogFold = { start: RegExp; end: RegExp };
export type LogSegment =
  | { type: "line"; line: LogLine }
  | { type: "group"; head: LogLine; body: LogLine[]; tail: LogLine | null };

/**
 * Splits lines into plain lines and folded groups. A group opens at a line that matches
 * `fold.start` and closes at the next line that matches `fold.end` (kept as its tail); a group
 * with no end yet (still running) simply runs to the last line. Nothing is dropped or reordered.
 */
export function foldLines(lines: readonly LogLine[], fold: LogFold | undefined): LogSegment[] {
  if (!fold) return lines.map((line) => ({ type: "line", line }));
  const out: LogSegment[] = [];
  let open: { head: LogLine; body: LogLine[] } | null = null;
  for (const line of lines) {
    if (open) {
      if (fold.end.test(line.line)) {
        out.push({ type: "group", head: open.head, body: open.body, tail: line });
        open = null;
      } else {
        open.body.push(line);
      }
    } else if (fold.start.test(line.line)) {
      open = { head: line, body: [] };
    } else {
      out.push({ type: "line", line });
    }
  }
  if (open) out.push({ type: "group", head: open.head, body: open.body, tail: null });
  return out;
}

export const downloadLines = (lines: LogLine[]) => `${lines.map((l) => l.line).join("\n")}\n`;

// The log well with a filter box, a line count and a Follow pill. `markIf` lines (like "Log
// truncated after") render as a centred note instead of a numbered line.
export function LogPane({
  label,
  lines,
  ended,
  failed,
  endText,
  markIf,
  fold,
  onDownload,
}: {
  label: string;
  lines: LogLine[];
  ended: LogEnd | null;
  failed: boolean;
  endText: (e: LogEnd) => string;
  markIf?: RegExp;
  /** Lines between a start and an end marker render as a group that can be collapsed. */
  fold?: LogFold;
  onDownload?: (shown: LogLine[]) => void;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [pinned, setPinned] = useState(true);
  const pin = useRef(true);
  const [q, setQ] = useState("");
  const needle = q.trim().toLowerCase();
  const shown = needle ? lines.filter((l) => l.line.toLowerCase().includes(needle)) : lines;

  // Follow the tail until the user scrolls up.
  // biome-ignore lint/correctness/useExhaustiveDependencies: runs when the shown lines change
  useEffect(() => {
    const el = box.current;
    if (el && pin.current) el.scrollTop = el.scrollHeight;
  }, [shown.length, ended]);

  const toBottom = () => {
    const el = box.current;
    if (!el) return;
    const reduced = matchMedia("(prefers-reduced-motion: reduce)").matches;
    el.scrollTo({ top: el.scrollHeight, behavior: reduced ? "auto" : "smooth" });
  };

  const renderLine = (l: LogLine) =>
    markIf?.test(l.line) ? (
      <div key={l.seq} className="ap-ll mark">
        {l.line}
      </div>
    ) : (
      <div key={l.seq} className="ap-ll">
        <span className="n">{l.seq + 1}</span>
        <span className="ts">{clock(l.ts)}</span>
        <span className="m">{l.line}</span>
      </div>
    );

  return (
    <>
      <div className="ap-tools">
        <input
          className="ap-inp"
          type="search"
          placeholder="filter lines…"
          aria-label={`Filter ${label.toLowerCase()} lines`}
          autoComplete="off"
          spellCheck={false}
          value={q}
          onChange={(e) => setQ(e.target.value)}
        />
        {onDownload && (
          <button
            type="button"
            className="btn sm"
            disabled={shown.length === 0}
            onClick={() => onDownload(shown)}
          >
            Download
          </button>
        )}
        <span className="ap-sm ap-num ml-auto">
          {needle ? `${shown.length} of ${lines.length} lines` : `${lines.length} lines`}
        </span>
      </div>
      <div className="ap-logwrap">
        <div
          ref={box}
          className="ap-log"
          role="log"
          aria-label={label}
          aria-live="off"
          // biome-ignore lint/a11y/noNoninteractiveTabindex: a scrollable region must be focusable
          tabIndex={0}
          onScroll={(e) => {
            const el = e.currentTarget;
            const at = el.scrollHeight - el.scrollTop - el.clientHeight < 24;
            pin.current = at;
            setPinned(at);
          }}
        >
          {foldLines(shown, needle ? undefined : fold).map((seg) =>
            seg.type === "line" ? (
              renderLine(seg.line)
            ) : (
              <details key={seg.head.seq} className="ap-fold" open>
                <summary className="ap-ll mark">
                  {seg.head.line.replace(/^==>\s*/, "")}
                  <span className="ap-fold-n">
                    {" "}
                    · {seg.body.length} {seg.body.length === 1 ? "line" : "lines"}
                  </span>
                </summary>
                {seg.body.map(renderLine)}
                {seg.tail && renderLine(seg.tail)}
              </details>
            ),
          )}
          {!ended && !failed && !needle && <div className="ap-ll cursor" aria-hidden="true" />}
          {ended && <div className="ap-ll mark">{endText(ended)}</div>}
        </div>
        <button
          type="button"
          className={cx("ap-follow", !pinned && "show")}
          tabIndex={pinned ? -1 : 0}
          onClick={toBottom}
        >
          <IconArrowDown {...ico} />
          Follow
        </button>
      </div>
    </>
  );
}
