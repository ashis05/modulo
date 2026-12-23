// Geometry for the metric graphs: small SVG, no charting library.
//
// A missing sample arrives as null (the contract's type says undefined). It is a
// gap: the line breaks, it is never drawn as zero.

export type Pt = number | null | undefined;

export const isNum = (p: Pt): p is number => typeof p === "number" && Number.isFinite(p);

// Runs of consecutive samples, as [first, last] index pairs.
export function runs(points: Pt[]): [number, number][] {
  const out: [number, number][] = [];
  let start = -1;
  points.forEach((p, i) => {
    if (isNum(p)) {
      if (start < 0) start = i;
    } else if (start >= 0) {
      out.push([start, i - 1]);
      start = -1;
    }
  });
  if (start >= 0) out.push([start, points.length - 1]);
  return out;
}

// Stretches with no sample between two samples (or at either end), as
// [first, last] index pairs. Drawn as a hatched band with a "no data" label.
export function gaps(points: Pt[]): [number, number][] {
  const out: [number, number][] = [];
  let start = -1;
  points.forEach((p, i) => {
    if (!isNum(p)) {
      if (start < 0) start = i;
    } else if (start >= 0) {
      out.push([start, i - 1]);
      start = -1;
    }
  });
  if (start >= 0) out.push([start, points.length - 1]);
  return out;
}

// One path per run. A lone sample becomes a dot (a zero-length segment with round caps).
export function paths(points: Pt[], x: (i: number) => number, y: (v: number) => number): string[] {
  return runs(points).map(([a, b]) => {
    if (a === b) return `M${x(a).toFixed(1)} ${y(points[a] as number).toFixed(1)}h0.01`;
    let d = "";
    for (let i = a; i <= b; i++) {
      d += `${i === a ? "M" : "L"}${x(i).toFixed(1)} ${y(points[i] as number).toFixed(1)}`;
    }
    return d;
  });
}

// A round top for the axis: 1, 2, 2.5, 5 or 10 times a power of ten.
export function niceMax(max: number): number {
  if (!(max > 0)) return 1;
  const pow = 10 ** Math.floor(Math.log10(max));
  const f = max / pow;
  const n = f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10;
  return n * pow;
}

export function maxOf(...lists: Pt[][]): number {
  let m = 0;
  for (const l of lists) for (const p of l) if (isNum(p) && p > m) m = p;
  return m;
}

// The limit joins the scale only when it is near the data; a limit far above it
// would flatten the line, so it is labelled but left off the graph.
export function scaleTop(
  dataMax: number,
  limit: number | undefined,
): { top: number; limitOn: boolean } {
  if (limit !== undefined && limit > 0 && (dataMax === 0 || limit <= dataMax * 4)) {
    return { top: niceMax(Math.max(dataMax, limit) * 1.05), limitOn: true };
  }
  return { top: niceMax(dataMax * 1.1), limitOn: false };
}

// Position of a unix-seconds time on the x axis, 0 to 1, or null when outside.
export function frac(ts: number, start: number, step: number, n: number): number | null {
  if (n < 2) return null;
  const f = (ts - start) / (step * (n - 1));
  return f >= 0 && f <= 1 ? f : null;
}

export const hasData = (lists: Pt[][]): boolean => lists.some((l) => l.some(isNum));
