import type { ObsMetricsResult, ObsSeries } from "@shared/contracts";
import { METRIC_RANGES, type MetricRange } from "@shared/obs";
import { IconChartLine, IconServerOff } from "@tabler/icons-react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import "../../styles/obs.css";
import { findDeployment, nearestCrash, type ObsTarget, obsErrorMessage } from "../../lib/obs";
import { hasData } from "../../lib/obsChart";
import { crashesQuery, METRICS_REFRESH_MS, metricsQuery } from "../../lib/queries";
import { Banner, Btn, Empty, ico } from "../ui";
import { type CrashLinks, CrashList, showCrashRow } from "./CrashList";
import { MetricChart } from "./MetricChart";
import { StatCardsView } from "./MetricStats";

const RANGE_LABEL: Record<MetricRange, string> = { "1h": "1 h", "24h": "24 h", "7d": "7 d" };

export function pickSeries(data: ObsMetricsResult, ...names: string[]): ObsSeries[] {
  return names.flatMap((n) => data.series.filter((s) => s.name === n));
}

// The graphs for one answer. Pure of data fetching, so it can be rendered in tests.
export function MetricsView({
  data,
  deploymentIds = [],
  onOpenDeployment,
  onCrash,
  stats = false,
}: {
  data: ObsMetricsResult;
  deploymentIds?: string[];
  onOpenDeployment?: (id: string) => void;
  onCrash?: (tsSeconds: number) => void;
  stats?: boolean; // the CPU, memory and network tiles above the graphs (app Metrics page)
}) {
  const common = {
    start: data.start,
    step: data.step,
    marks: data.marks,
    deploymentFor: (short: string | undefined) => findDeployment(short, deploymentIds),
    onOpenDeployment,
    onCrash,
  };
  const cpu = pickSeries(data, "cpu");
  const mem = pickSeries(data, "memory");
  const net = pickSeries(data, "net_in", "net_out");
  const card = (title: string, body: ReactNode) => (
    <div className="mc-card">
      <div className="top">
        <h3>{title}</h3>
      </div>
      {body}
    </div>
  );
  return (
    <>
      {stats && <StatCardsView data={data} wrap={(c) => c} />}
      <div className="ap-grid two">
        {cpu.length > 0 && card("CPU", <MetricChart title="CPU" series={cpu} {...common} />)}
        {mem.length > 0 && card("Memory", <MetricChart title="Memory" series={mem} {...common} />)}
        {net.length > 0 &&
          card(
            "Network",
            <MetricChart
              title="Network"
              series={net}
              labels={net.map((s) => (s.name === "net_in" ? "in" : "out"))}
              {...common}
            />,
          )}
      </div>
    </>
  );
}

export function MetricsLegend({ deployments }: { deployments: boolean }) {
  return (
    <div className="mc-legend">
      {deployments && (
        <span>
          <i className="dep" />
          Deployment
        </span>
      )}
      <span>
        <i className="cr" />
        Crash
      </span>
      <span>
        <i className="dash" />
        Limit
      </span>
      <span>
        <i className="gp" />
        No data
      </span>
      <span>Click a marker to open the deployment or find the crash below.</span>
    </div>
  );
}

// The metrics screen: range, graphs, and the crash list under them.
export function MetricsPanel({
  target,
  running,
  canLines,
  links,
  deploymentIds,
  onOpenDeployment,
}: {
  target: ObsTarget;
  running?: boolean; // false: nothing deployed (or not running)
  canLines: boolean;
  links: CrashLinks;
  deploymentIds?: string[];
  onOpenDeployment?: (id: string) => void;
}) {
  const [range, setRange] = useState<MetricRange>("24h");
  const q = useQuery({ ...metricsQuery(target, range), enabled: running !== false });
  const crashes = useInfiniteQuery(crashesQuery(target));
  const rows = crashes.data?.pages.flatMap((p) => p.crashes) ?? [];
  const data = q.data;

  const onCrash = (ts: number) => {
    const c = nearestCrash(rows, ts);
    if (c) showCrashRow(c.id);
  };

  let body: React.ReactNode;
  if (running === false) {
    body = (
      <Empty
        icon={<IconServerOff {...ico} className="ico lg" />}
        title={target.kind === "app" ? "Not deployed yet" : "This database isn't running"}
      >
        Graphs appear once something is running. Crashes from earlier stay listed below.
      </Empty>
    );
  } else if (q.isError) {
    body = (
      <Banner
        tone="bad"
        acts={
          <Btn size="sm" onClick={() => void q.refetch()}>
            Try again
          </Btn>
        }
      >
        <b>Couldn't load metrics.</b> {obsErrorMessage(q.error)}
      </Banner>
    );
  } else if (!data) {
    body = (
      <div className="ap-grid two" aria-busy="true">
        <div className="ap-sk block" />
        <div className="ap-sk block" />
      </div>
    );
  } else if (data.unavailable) {
    body = (
      <Banner
        tone="bad"
        acts={
          <Btn size="sm" onClick={() => void q.refetch()}>
            Try again
          </Btn>
        }
      >
        <b>Metrics are unavailable.</b> The metrics store isn't answering right now. Crashes below
        still work.
      </Banner>
    );
  } else if (data.no_container) {
    body = (
      <Empty
        icon={<IconServerOff {...ico} className="ico lg" />}
        title={target.kind === "app" ? "Not deployed yet" : "This database isn't running"}
      >
        Nothing has run here in this range.
      </Empty>
    );
  } else if (!hasData(data.series.map((s) => s.points))) {
    body = (
      <Empty icon={<IconChartLine {...ico} className="ico lg" />} title="No data yet">
        Graphs fill in about a minute after a container starts. Try a shorter range, or check back
        soon.
      </Empty>
    );
  } else {
    body = (
      <>
        <MetricsView
          data={data}
          deploymentIds={deploymentIds}
          onOpenDeployment={onOpenDeployment}
          onCrash={onCrash}
          stats={target.kind === "app"}
        />
        <MetricsLegend deployments={target.kind === "app"} />
        <p className="ap-sm obs-refresh">
          {q.isFetching
            ? "Refreshing…"
            : `Refreshes every ${METRICS_REFRESH_MS / 1000} seconds while this tab is open.`}
        </p>
      </>
    );
  }

  return (
    <>
      <div className="obs-top">
        <fieldset className="obs-seg" aria-label="Time range">
          {METRIC_RANGES.map((r) => (
            <button key={r} type="button" aria-pressed={range === r} onClick={() => setRange(r)}>
              {RANGE_LABEL[r]}
            </button>
          ))}
        </fieldset>
      </div>
      {body}
      <CrashList target={target} canLines={canLines} links={links} />
    </>
  );
}
