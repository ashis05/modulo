import type { ObsTailBatch } from "@shared/contracts";
import { IconArrowDown, IconDownload, IconPlayerPlay } from "@tabler/icons-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  capEntries,
  downloadText,
  type Entry,
  filterStream,
  gapEntry,
  liveWaitingText,
  MAX_LIVE_ENTRIES,
  markEntry,
  mergeEntries,
  NO_RECONNECT,
  ObsError,
  type ObsTarget,
  obsBase,
  obsErrorMessage,
  type StreamFilter,
} from "../../lib/obs";
import { RESUMABLE, TailSession, type TailState } from "../../lib/obsRequest";
import { useAgentOnline } from "../../lib/queries";
import { Select } from "../Select";
import { Banner, Btn, ico } from "../ui";
import { LogList, type LogListHandle } from "./LogList";
import { saveText } from "./saveText";

// Live logs hide after this long in a background tab, and come back with a gap marker.
export const HIDDEN_STOP_MS = 2 * 60_000;
const QUIET_MS = 20_000;

type Stop = Extract<TailState, { status: "stopped" }>;

// A batch becomes entries: a "skipped" marker first, then lines and markers by time.
export function batchEntries(b: ObsTailBatch, nextId: () => number): Entry[] {
  const out: Entry[] = [];
  if (b.skipped && b.skipped > 0) {
    out.push(
      markEntry(nextId(), { ts: new Date().toISOString(), kind: "skipped", count: b.skipped }),
    );
  }
  out.push(...mergeEntries(b.lines ?? [], b.marks, nextId));
  return out;
}

export function stopMessage(reason: string): string {
  if (reason === "expired") return "The live view ended after 30 minutes.";
  if (reason === "hidden") return "Live view paused while this tab was hidden.";
  return obsErrorMessage(new ObsError(reason));
}

export function LiveLogs({ target, filename }: { target: ObsTarget; filename: string }) {
  const [entries, setEntries] = useState<Entry[]>([]);
  const [added, setAdded] = useState(0);
  const [tail, setTail] = useState<TailState>({ status: "connecting" });
  const [filter, setFilter] = useState<StreamFilter>("all");
  const [follow, setFollow] = useState(true);
  const [unseen, setUnseen] = useState(0);
  const [quiet, setQuiet] = useState(false);
  const list = useRef<LogListHandle>(null);
  const followRef = useRef(true);
  const ids = useRef(0);
  const queue = useRef<Entry[]>([]);
  const frame = useRef(0);
  const session = useRef<TailSession | null>(null);
  const gotAny = useRef(false);

  const nextId = useCallback(() => ids.current++, []);
  // Nothing received yet and still connecting or waiting: ask whether the agent is up.
  const waiting =
    added === 0 &&
    (tail.status === "connecting" || tail.status === "reconnecting" || tail.status === "live");
  const online = useAgentOnline(target.slug, waiting);

  const flush = useCallback(() => {
    frame.current = 0;
    const add = queue.current;
    queue.current = [];
    if (add.length === 0) return;
    setAdded((n) => n + add.length);
    if (!followRef.current) setUnseen((n) => n + add.length);
    setEntries((prev) => {
      const next = capEntries(prev.concat(add), MAX_LIVE_ENTRIES);
      return next.entries;
    });
  }, []);

  const push = useCallback(
    (add: Entry[]) => {
      if (add.length === 0) return;
      queue.current = capEntries(queue.current.concat(add), MAX_LIVE_ENTRIES).entries;
      if (!frame.current) frame.current = requestAnimationFrame(flush);
    },
    [flush],
  );

  const begin = useCallback(
    (gap: boolean) => {
      session.current?.stop();
      if (gap) push([gapEntry(nextId(), new Date().toISOString())]);
      gotAny.current = false;
      setQuiet(false);
      const s = new TailSession(obsBase(target), {
        onBatch: (b) => {
          gotAny.current = true;
          setQuiet(false);
          push(batchEntries(b, nextId));
        },
        onGap: () => push([gapEntry(nextId(), new Date().toISOString())]),
        onState: setTail,
      });
      session.current = s;
      s.start();
    },
    [target, push, nextId],
  );

  // Start on mount; close the stream and end the tail on unmount (and on page hide).
  useEffect(() => {
    begin(false);
    const bye = () => session.current?.stop();
    window.addEventListener("pagehide", bye);
    return () => {
      window.removeEventListener("pagehide", bye);
      session.current?.stop();
      session.current = null;
      if (frame.current) cancelAnimationFrame(frame.current);
      frame.current = 0;
    };
  }, [begin]);

  // A hidden tab for two minutes stops the tail; coming back opens a new one.
  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | null = null;
    let hiddenStop = false;
    const onVis = () => {
      if (document.visibilityState === "hidden") {
        timer = setTimeout(() => {
          hiddenStop = true;
          session.current?.stop();
          setTail({ status: "stopped", reason: "hidden" });
        }, HIDDEN_STOP_MS);
      } else {
        if (timer) clearTimeout(timer);
        timer = null;
        if (hiddenStop) {
          hiddenStop = false;
          begin(true);
        }
      }
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      document.removeEventListener("visibilitychange", onVis);
      if (timer) clearTimeout(timer);
    };
  }, [begin]);

  // No lines for a while: say what it could mean (the app may just be quiet).
  useEffect(() => {
    if (tail.status !== "live" && tail.status !== "connecting") return;
    const t = setTimeout(() => {
      if (!gotAny.current) setQuiet(true);
    }, QUIET_MS);
    return () => clearTimeout(t);
  }, [tail.status]);

  const onFollow = useCallback((atBottom: boolean) => {
    followRef.current = atBottom;
    setFollow(atBottom);
    if (atBottom) setUnseen(0);
  }, []);

  const dropped = added - entries.length;
  const shown = useMemo(() => filterStream(entries, filter), [entries, filter]);
  const stopped: Stop | null = tail.status === "stopped" ? tail : null;
  const resumable =
    stopped !== null && (RESUMABLE.has(stopped.reason) || stopped.reason === "hidden");

  return (
    <div className="obs-logv">
      <div className="obs-bar">
        <span className="obs-state" role="status">
          <span
            className={`st ${tail.status === "live" ? "ready" : stopped ? "cancelled" : "building"} only`}
          >
            <i aria-hidden="true" />
          </span>
          {tail.status === "live" && "Live"}
          {tail.status === "connecting" && "Connecting…"}
          {tail.status === "reconnecting" && "Reconnecting…"}
          {stopped && "Stopped"}
        </span>
        <span className="sp" />
        <div className="sel">
          <Select
            label="Stream"
            value={filter}
            onValueChange={(v) => setFilter(v as StreamFilter)}
            options={[
              { value: "all", label: "stdout + stderr" },
              { value: "stdout", label: "stdout only" },
              { value: "stderr", label: "stderr only" },
            ]}
          />
        </div>
        <Btn
          size="sm"
          kind="ghost"
          icon={<IconDownload {...ico} />}
          aria-label="Download these lines as text"
          disabled={shown.length === 0}
          onClick={() => saveText(`${filename}-live.txt`, downloadText(shown, true))}
        >
          <span className="hide-m">Download</span>
        </Btn>
      </div>
      {stopped && (
        <div className="obs-pad">
          <Banner
            tone={NO_RECONNECT.has(stopped.reason) ? "bad" : "run"}
            acts={
              resumable ? (
                <Btn size="sm" icon={<IconPlayerPlay {...ico} />} onClick={() => begin(true)}>
                  Resume
                </Btn>
              ) : undefined
            }
          >
            {stopMessage(stopped.reason)}
          </Banner>
        </div>
      )}
      {dropped > 0 && (
        <div className="obs-foot obs-foot-top">
          Showing the newest {MAX_LIVE_ENTRIES.toLocaleString("en-US")} lines.{" "}
          {dropped.toLocaleString("en-US")} older lines were dropped to keep this page light.
        </div>
      )}
      <div className="ol-wrap">
        {shown.length === 0 ? (
          <div className="ol-empty" role="status">
            {filter !== "all" && entries.length > 0
              ? `No ${filter} lines yet.`
              : liveWaitingText(online, quiet)}
          </div>
        ) : (
          <LogList
            entries={shown}
            label="Live logs"
            showStream
            follow={follow}
            onFollow={onFollow}
            handle={list}
            fade
          />
        )}
        {!follow && shown.length > 0 && (
          <button
            type="button"
            className="ol-pill"
            onClick={() => {
              onFollow(true);
              list.current?.toBottom();
            }}
          >
            <IconArrowDown {...ico} />
            {unseen > 0 ? `${unseen} new ${unseen === 1 ? "line" : "lines"}` : "Follow"}
          </button>
        )}
      </div>
    </div>
  );
}
