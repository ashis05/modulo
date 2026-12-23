import { Link } from "@tanstack/react-router";
import type { CrashLinks } from "../components/obs/CrashList";
import { LogsPanel } from "../components/obs/LogsPanel";
import { MetricsPanel } from "../components/obs/MetricsPanel";
import { PageHeader } from "../components/ui";
import { windowFromSearch } from "../lib/obs";

// The Logs and Metrics tabs of a managed database. Logs need
// `database.logs` (developer); metrics and the crash facts need only `metrics.view`.
// Both only hide: the API refuses what the role can't do.

export function DatabaseLogs({
  slug,
  db,
  kind,
  allowed,
  needs,
  running,
  from,
  to,
}: {
  slug: string;
  db: string;
  kind: string;
  allowed: boolean;
  needs?: string;
  running: boolean;
  from?: string;
  to?: string;
}) {
  return (
    <div className="db-page db-obs">
      <PageHeader
        label={`${db} · ${kind === "redis" ? "redis" : "postgres"} server log`}
        title="Logs"
        sub={<span>{db}</span>}
      />
      <LogsPanel
        target={{ kind: "database", slug, name: db }}
        allowed={allowed}
        needs={needs}
        running={running}
        dbKind={kind}
        initialWindow={windowFromSearch(from, to)}
      />
    </div>
  );
}

export function DatabaseMetrics({
  slug,
  db,
  canLines,
  running,
}: {
  slug: string;
  db: string;
  canLines: boolean;
  running: boolean;
}) {
  const links: CrashLinks = {
    logs: (w, children) => (
      <Link
        to="/projects/$slug/databases/$db/logs"
        params={{ slug, db }}
        search={{ from: w.from, to: w.to }}
        className="btn sm ghost"
      >
        {children}
      </Link>
    ),
  };
  return (
    <div className="db-page db-obs">
      <PageHeader label={`${db} · metrics`} title="Metrics" sub={<span>{db}</span>} />
      <MetricsPanel
        target={{ kind: "database", slug, name: db }}
        running={running}
        canLines={canLines}
        links={links}
      />
    </div>
  );
}
