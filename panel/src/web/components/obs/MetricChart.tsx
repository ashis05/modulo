import type { ObsMark, ObsSeries } from "@shared/contracts";
import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import "../../styles/obs.css";
import { fmtCoresLimit, fmtUnit, markerAction, shortTime } from "../../lib/obs";
import { frac, gaps, isNum, maxOf, paths, scaleTop } from "../../lib/obsChart";
import { cssRef } from "./css";

const W = 1000;
const H = 100;

export type ChartProps = {
  title: string;
  series: ObsSeries[]; // one or two lines on one scale
  labels?: string[]; // legend names, same order as `series`
  start: number; // unix seconds of the first point
  step: number; // seconds between points
  marks?: ObsMark[];
  // A deployment marker's short id to the deployment that can be opened, if listed.
  deploymentFor?: (short: string | undefined) => string | undefined;
  onOpenDeployment?: (id: string) => void;
  onCrash?: (tsSeconds: number) => void;
};

const unixOf = (iso: string) => Date.parse(iso) / 1000;

// One stroke. The attribute `d` is what every browser draws; where CSS `d: path()` is supported
// (Chromium) the same value is also set through the CSSOM, so a refresh with new points tweens
// the existing stroke (see .mc-line in obs.css) instead of redrawing it.
function Stroke({ d, className }: { d: string; className: string }) {
  const ref = useRef<SVGPathElement>(null);
  useLayoutEffect(() => {
    ref.current?.style.setProperty("d", `path("${d}")`);
  }, [d]);
  return <path ref={ref} className={className} d={d} />;
}

function limitText(unit: string, limit: number): string {
  return unit === "cores" ? fmtCoresLimit(limit) : fmtUnit(unit, limit);
}

// One metric card. SVG only. A missing sample (null) breaks the line and gets a
// hatched band with a "no data" label; it is never drawn as zero. The graph can be
// read with a pointer or the arrow keys.
export function MetricChart({
  title,
  series,
  labels,
  start,
  step,
  marks,
  deploymentFor,
  onOpenDeployment,
  onCrash,
}: ChartProps) {
  const hatch = useId();
  const first = series[0];
  const n = first?.points.length ?? 0;
  const unit = first?.unit ?? "";
  const lists = series.map((s) => s.points);
  const limit = series.find((s) => isNum(s.limit))?.limit;
  const { top, limitOn } = scaleTop(maxOf(...lists), limit);
  const x = (i: number) => (n < 2 ? 0 : (i / (n - 1)) * W);
  const y = (v: number) => H - (Math.min(v, top) / top) * H;
  const [at, setAt] = useState<number | null>(null);
  // First paint: the plot is revealed left to right once (1 s, --ease-draw). It never closes again,
  // so later data updates tween in place rather than replaying the draw.
  const [drawn, setDrawn] = useState(false);
  useEffect(() => {
    const f = requestAnimationFrame(() => setDrawn(true));
    return () => cancelAnimationFrame(f);
  }, []);

  const end = start + step * Math.max(0, n - 1);
  const stamp = (i: number) => shortTime(start + step * i);

  const move = (clientX: number, el: HTMLElement) => {
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || n < 2) return;
    setAt(Math.max(0, Math.min(n - 1, Math.round(((clientX - r.left) / r.width) * (n - 1)))));
  };

  const tip = (() => {
    if (at === null) return "";
    const parts = series.map((s, k) => {
      const v = s.points[at];
      const name = labels?.[k] ?? s.name;
      return `${series.length > 1 ? `${name} ` : ""}${isNum(v) ? fmtUnit(s.unit, v) : "no data"}`;
    });
    return `${stamp(at)} · ${parts.join(", ")}`;
  })();

  const mk = (marks ?? []).filter((m) => m.kind === "deploy" || m.kind === "crash");

  return (
    <div className="mc">
      <div className="mc-head">
        {series.map((s, k) => (
          <span key={s.name}>
            {labels?.[k] && <span className="muted sm">{labels[k]} </span>}
            <span className="big">{isNum(s.now) ? fmtUnit(s.unit, s.now) : "no data"}</span>
            <span className="muted sm"> now</span>
            {isNum(s.peak) && <span className="muted sm"> · peak {fmtUnit(s.unit, s.peak)}</span>}
          </span>
        ))}
        {limit !== undefined && (
          <span className="muted sm">
            limit {limitText(unit, limit)}
            {!limitOn && " (off the scale)"}
          </span>
        )}
      </div>
      {/* biome-ignore lint/a11y/useSemanticElements: a graph has no native element; it takes the arrow keys */}
      <div
        className="mc-plot"
        role="group"
        aria-label={`${title} over time. Use the left and right arrow keys to read values.`}
        // biome-ignore lint/a11y/noNoninteractiveTabindex: keyboard reading of the graph
        tabIndex={0}
        onPointerMove={(e) => move(e.clientX, e.currentTarget)}
        onPointerLeave={() => setAt(null)}
        onBlur={() => setAt(null)}
        onKeyDown={(e) => {
          if (n < 2) return;
          if (e.key === "ArrowLeft") setAt((v) => Math.max(0, (v ?? n) - 1));
          else if (e.key === "ArrowRight") setAt((v) => Math.min(n - 1, (v ?? -1) + 1));
          else if (e.key === "Home") setAt(0);
          else if (e.key === "End") setAt(n - 1);
          else return;
          e.preventDefault();
        }}
      >
        <svg
          className={drawn ? "mc-svg go" : "mc-svg"}
          viewBox={`0 0 ${W} ${H}`}
          preserveAspectRatio="none"
          aria-hidden="true"
        >
          <defs>
            <pattern
              id={hatch}
              width="8"
              height="8"
              patternUnits="userSpaceOnUse"
              patternTransform="rotate(45)"
            >
              <line x1="0" y1="0" x2="0" y2="8" className="mc-hatch" />
            </pattern>
          </defs>
          {[0.25, 0.5, 0.75, 1].map((f) => (
            <line key={f} className="mc-grid" x1={0} x2={W} y1={H - f * H} y2={H - f * H} />
          ))}
          {gaps(first?.points ?? []).map(([a, b]) => (
            <rect
              key={`${a}-${b}`}
              data-gap=""
              x={Math.max(0, x(a - 0.5))}
              width={Math.max(4, Math.min(W, x(b + 0.5)) - Math.max(0, x(a - 0.5)))}
              y={0}
              height={H}
              fill={`url(#${hatch})`}
            >
              <title>No data</title>
            </rect>
          ))}
          {limitOn && limit !== undefined && (
            <line className="mc-limit" x1={0} x2={W} y1={y(limit)} y2={y(limit)} />
          )}
          {series.map((s, k) =>
            paths(s.points, x, y).map((d, j) => (
              <Stroke
                // biome-ignore lint/suspicious/noArrayIndexKey: a stable slot per run so a refresh tweens it
                key={`${s.name}-${j}`}
                className={k === 0 ? "mc-line" : "mc-line two"}
                d={d}
              />
            )),
          )}
          {at !== null && <line className="mc-cursor" x1={x(at)} x2={x(at)} y1={0} y2={H} />}
        </svg>
        {mk.map((m, i) => {
          const f = frac(unixOf(m.ts), start, step, n);
          if (f === null) return null;
          const left = `${(f * 100).toFixed(2)}%`;
          const when = shortTime(m.ts);
          const act = markerAction(m, deploymentFor ?? (() => undefined));
          const key = `${m.kind}-${m.ts}-${i}`;
          const clickable =
            act?.type === "crash" ? !!onCrash : act?.type === "deployment" && !!onOpenDeployment;
          return (
            <span key={key}>
              <span className={`mc-mkline ${m.kind}`} ref={cssRef({ left })} aria-hidden="true" />
              {clickable ? (
                <button
                  type="button"
                  className={`mc-mk ${m.kind}`}
                  ref={cssRef({ left })}
                  aria-label={
                    m.kind === "crash"
                      ? `Crash at ${when}. Show it in the crash list.`
                      : `Deployment ${m.deployment ?? ""} went live at ${when}. Open it.`
                  }
                  title={
                    m.kind === "crash"
                      ? `Crash at ${when}`
                      : `Deployment ${m.deployment ?? ""} at ${when}`
                  }
                  onClick={() => {
                    if (act?.type === "crash") onCrash?.(act.ts);
                    else if (act?.type === "deployment") onOpenDeployment?.(act.id);
                  }}
                >
                  <span />
                </button>
              ) : (
                <span
                  className={`mc-mk idle ${m.kind}`}
                  ref={cssRef({ left })}
                  role="img"
                  aria-label={`${m.kind === "crash" ? "Crash" : "Deployment"} at ${when}`}
                  title={`${m.kind === "crash" ? "Crash" : "Deployment"} at ${when}`}
                >
                  <span />
                </span>
              )}
            </span>
          );
        })}
      </div>
      <div className="mc-axis" aria-hidden="true">
        <span>{shortTime(start)}</span>
        <span>{shortTime((start + end) / 2)}</span>
        <span>{shortTime(end)}</span>
      </div>
      <div className="mc-tip" role="status" aria-live="polite">
        {tip}
      </div>
    </div>
  );
}
