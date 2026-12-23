import {
  type Ref,
  useCallback,
  useImperativeHandle,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import "../../styles/obs.css";
import { clock, type Entry } from "../../lib/obs";
import { cx } from "../ui";
import { cssRef } from "./css";

export const ROW_H = 21;
const OVERSCAN = 12;

export type LogListHandle = { toBottom(): void };

// A fixed-row-height window over the entries: only the rows in view (plus a few)
// are in the DOM, so thousands of lines cost the same as a screenful. Text is
// put in as a React text node (never as HTML); `Entry.text` is already sanitised.
export function LogList({
  entries,
  label,
  showStream = false,
  withDate = false,
  follow,
  onFollow,
  handle,
  fade = false,
}: {
  entries: Entry[];
  label: string;
  showStream?: boolean; // Live only: History lines carry no stream
  withDate?: boolean;
  follow: boolean;
  onFollow: (atBottom: boolean) => void;
  handle?: Ref<LogListHandle>;
  fade?: boolean;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [top, setTop] = useState(0);
  const [view, setView] = useState(560);
  const firstId = useRef<number | null>(null);
  // Rows that arrived since the last commit fade in (120 ms, see obs.css). The first render and
  // scrolling back over old rows never fade; `fade` turns it off (History).
  const lastId = useRef<number | null>(null);
  const edge = lastId.current;

  useImperativeHandle(handle, () => ({
    toBottom() {
      const el = box.current;
      if (el) el.scrollTop = el.scrollHeight;
    },
  }));

  // Keep the reader's place: following sticks to the bottom; older lines added
  // at the top push the content down, so scroll by the same amount.
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    setView(el.clientHeight);
    const prev = firstId.current;
    const first = entries[0]?.id ?? null;
    if (prev !== null && first !== prev) {
      const at = entries.findIndex((e) => e.id === prev);
      if (at > 0) el.scrollTop += at * ROW_H;
    }
    firstId.current = first;
    lastId.current = entries[entries.length - 1]?.id ?? null;
    if (follow) el.scrollTop = el.scrollHeight;
  }, [entries, follow]);

  const onScroll = useCallback(
    (e: React.UIEvent<HTMLDivElement>) => {
      const el = e.currentTarget;
      setTop(el.scrollTop);
      setView(el.clientHeight);
      onFollow(el.scrollHeight - el.scrollTop - el.clientHeight < 24);
    },
    [onFollow],
  );

  const total = entries.length * ROW_H;
  const from = Math.max(0, Math.floor(top / ROW_H) - OVERSCAN);
  const to = Math.min(entries.length, Math.ceil((top + view) / ROW_H) + OVERSCAN);
  const rows = entries.slice(from, to);

  return (
    <div
      ref={box}
      className="ol"
      role="log"
      aria-label={label}
      aria-live="off"
      // biome-ignore lint/a11y/noNoninteractiveTabindex: a scrollable region must be focusable
      tabIndex={0}
      onScroll={onScroll}
    >
      <div ref={cssRef({ height: `${total}px` })} />
      <div className="ol-rows" ref={cssRef({ top: `${from * ROW_H}px` })}>
        {rows.map((e) =>
          e.kind === "mark" ? (
            <div key={e.id} className={cx("l", "mark", e.mark)}>
              {`-- ${e.text} --`}
            </div>
          ) : (
            <div
              key={e.id}
              className={cx(
                "l",
                e.stream === "stderr" && showStream && "err",
                fade && edge !== null && e.id > edge && "new",
              )}
            >
              <span className="ts">{clock(e.ts, withDate)}</span>
              {showStream && <span className="sx">{e.stream === "stderr" ? "err" : ""}</span>}
              {e.text}
            </div>
          ),
        )}
      </div>
    </div>
  );
}
