import type { ObsMetricsResult } from "@shared/contracts";
import { useQuery } from "@tanstack/react-query";
import type { ReactNode } from "react";
import "../../styles/obs.css";
import { fmtBytes, fmtCoresLimit, fmtCpu, fmtRate, type ObsTarget } from "../../lib/obs";
import { isNum, maxOf, type Pt, paths } from "../../lib/obsChart";
import { metricsQuery } from "../../lib/queries";

export function Spark({ points }: { points: Pt[] }) {
  const n = points.length;
  const top = maxOf(points) || 1;
  const d = paths(
    points,
    (i) => (n < 2 ? 0 : (i / (n - 1)) * 100),
    (v) => 30 - (v / top) * 28,
  );
  return (
    <svg className="spark" viewBox="0 0 100 32" preserveAspectRatio="none" aria-hidden="true">
      {d.map((p) => (
        <path key={p.slice(0, 24)} d={p} />
      ))}
    </svg>
  );
}

const last = (p: Pt[]): number | undefined => {
  for (let i = p.length - 1; i >= 0; i--) if (isNum(p[i])) return p[i] as number;
  return undefined;
};

// CPU, memory and network on the overview, with a sparkline each.
export function StatCardsView({
  data,
  wrap,
}: {
  data: ObsMetricsResult;
  wrap: (card: ReactNode) => ReactNode;
}) {
  const by = (n: string) => data.series.find((s) => s.name === n);
  const cpu = by("cpu");
  const mem = by("memory");
  const nin = by("net_in");
  const nout = by("net_out");
  const net: Pt[] = (nin?.points ?? nout?.points ?? []).map((_, i) => {
    const a = nin?.points[i];
    const b = nout?.points[i];
    return isNum(a) || isNum(b) ? (isNum(a) ? a : 0) + (isNum(b) ? b : 0) : null;
  });
  const card = (label: string, now: string | undefined, sub: string, points: Pt[]) =>
    wrap(
      <div className="ap-stat">
        <div className="ap-label">{label}</div>
        <div className="ap-big">{now ?? "no data"}</div>
        <Spark points={points} />
        <div className="ap-sm">{sub}</div>
      </div>,
    );
  return (
    <div className="ap-stats">
      {cpu &&
        card(
          "CPU",
          isNum(cpu.now) ? fmtCpu(cpu.now) : undefined,
          isNum(cpu.limit) ? `of ${fmtCoresLimit(cpu.limit)}` : "last 24 hours",
          cpu.points,
        )}
      {mem &&
        card(
          "Memory",
          isNum(mem.now) ? fmtBytes(mem.now) : undefined,
          isNum(mem.limit) ? `of ${fmtBytes(mem.limit)}` : "last 24 hours",
          mem.points,
        )}
      {(nin || nout) &&
        card(
          "Network",
          last(net) === undefined ? undefined : fmtRate(last(net) as number),
          "in + out",
          net,
        )}
    </div>
  );
}

export function MetricStats({
  target,
  wrap,
}: {
  target: ObsTarget;
  wrap: (card: ReactNode) => ReactNode;
}) {
  const q = useQuery(metricsQuery(target, "24h"));
  const d = q.data;
  if (!d || d.unavailable || d.no_container || d.series.length === 0) return null;
  return <StatCardsView data={d} wrap={wrap} />;
}
