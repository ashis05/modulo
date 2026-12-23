import { IconDatabase } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { Outlet, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import type { ReactNode } from "react";
import "../styles/db-browser.css";
import { DatabaseDump } from "../components/DatabaseDump";
import { SectionGate } from "../components/SectionGate";
import { DbSidebar, DbSidebarLoading } from "../components/Sidebars";
import { Backlink, cx, Empty, ErrorBanner, ico, Skeleton } from "../components/ui";
import { useProjectAccess } from "../lib/access";
import { DB_NAV, type DbSection, NEEDS_READY } from "../lib/nav";
import { type DbMeta, dbMetaQuery } from "../lib/queries";
import { useTitle } from "../lib/title";
import { DatabaseAccess } from "./DatabaseAccess";
import { DatabaseBackups } from "./DatabaseBackups";
import { DatabaseConnect } from "./DatabaseConnect";
import { DatabaseConsole } from "./DatabaseConsole";
import { DatabaseLogs, DatabaseMetrics } from "./DatabaseObs";
import { DatabaseTables } from "./DatabaseTables";
import { RedisKeys } from "./RedisKeys";

const STATUS: Record<string, { cls: string; label: string }> = {
  ready: { cls: "ready", label: "Running" },
  creating: { cls: "building", label: "Starting" },
  restarting: { cls: "building", label: "Restarting" },
  error: { cls: "failed", label: "Error" },
  deleting: { cls: "cancelled", label: "Deleting" },
};

export function DbStatus({ status }: { status: string }) {
  const s = STATUS[status] ?? { cls: "queued", label: status };
  return (
    <span className={cx("st", s.cls, "pill")}>
      <i aria-hidden="true" />
      {s.label}
    </span>
  );
}

export function kindLabel(meta: DbMeta): string {
  return `${meta.kind}${meta.version ? ` ${meta.version}` : ""}`;
}

// The database layout: the sidebar (components/Sidebars.tsx) and the section routes (router.tsx)
// replace the old tab strip, and each section page draws its own header.
// Tables is full-bleed (its page sets a body class, see DatabaseTables). The layout adds no
// header of its own. Which section a bare or old URL lands on is decided in lib/nav.ts
// (resolveDbSection) and the route's beforeLoad.

// The layout without its data hooks, so it can be rendered in tests.
export function DatabaseDetailView({ children }: { children?: ReactNode }) {
  return <>{children}</>;
}

// One section's page. A locked section shows the lock and the reason; a database that is not
// ready shows the empty state for the sections that need it, while Logs, Metrics and Backups
// still render (a crashed database's logs and restore are what you need then).
export function DbSectionView({
  section,
  slug,
  db,
  meta,
  allowed,
  needs,
  canWrite,
  canLogs,
  from,
  to,
  dump,
  onOpenConsole,
}: {
  section: DbSection;
  slug: string;
  db: string;
  meta: DbMeta;
  allowed: boolean; // the section's action (nav table)
  needs?: string; // the role the action needs, for the lock text
  canWrite: boolean;
  canLogs: boolean;
  from?: string;
  to?: string;
  // The Download SQL dump button, built by the caller only when the actions list allows it
  // (database.dump) and the database is a ready Postgres. Shown in the Tables and Backups headers.
  dump?: ReactNode;
  // "Open in console" on the Tables page: the router navigates to /console.
  onOpenConsole?: () => void;
}) {
  const label = DB_NAV.find((i) => i.seg === section)?.label ?? section;
  if (!allowed) {
    return (
      <SectionGate allowed={false} title={label} needs={needs}>
        {null}
      </SectionGate>
    );
  }
  if (NEEDS_READY.includes(section) && meta.status !== "ready") {
    return (
      <Empty icon={<IconDatabase {...ico} className="ico lg" />} title="This database isn't ready">
        {meta.status === "error"
          ? "It stopped with an error. Open Logs or Backups, or go to Databases to retry."
          : "Try again when it shows Running. This page checks every few seconds."}
      </Empty>
    );
  }
  switch (section) {
    case "tables":
      return (
        <DatabaseTables
          key="tables"
          slug={slug}
          db={db}
          onOpenConsole={onOpenConsole}
          extraActs={dump}
          canWrite={canWrite}
          guard={meta.readOnlyGuard}
        />
      );
    case "console":
      return (
        <DatabaseConsole
          key="console"
          slug={slug}
          db={db}
          canWrite={canWrite}
          guard={meta.readOnlyGuard}
        />
      );
    case "keys":
      return <RedisKeys key="keys" slug={slug} db={db} canWrite={canWrite} />;
    case "access":
      return <DatabaseAccess key="access" slug={slug} db={db} />;
    case "connect":
      return <DatabaseConnect key="connect" slug={slug} db={db} kind={meta.kind} />;
    case "metrics":
      return (
        <DatabaseMetrics
          key="metrics"
          slug={slug}
          db={db}
          canLines={canLogs}
          running={meta.status === "ready"}
        />
      );
    case "backups":
      return <DatabaseBackups key="backups" slug={slug} db={db} acts={dump} />;
    case "logs":
      return (
        <DatabaseLogs
          key="logs"
          slug={slug}
          db={db}
          kind={meta.kind}
          allowed={canLogs}
          running={meta.status === "ready"}
          from={from}
          to={to}
        />
      );
  }
}

// The layout route's component: the sidebar, the header, and the outlet.
export function DatabaseDetail() {
  const { slug, db } = useParams({ strict: false }) as { slug: string; db: string };
  useTitle(db);
  const access = useProjectAccess(slug);
  const meta = useQuery(dbMetaQuery(slug, db));

  if (meta.isError) return <ErrorBanner error={meta.error} retry={() => meta.refetch()} />;
  if (meta.isPending || access.loading) {
    return (
      <>
        <DbSidebarLoading slug={slug} db={db} />
        <Skeleton w="30%" h={28} />
        <Skeleton w="100%" h={160} mt={16} />
      </>
    );
  }
  if (!meta.data) {
    return (
      <>
        <Backlink to={`/projects/${slug}/databases`}>Databases</Backlink>
        <Empty icon={<IconDatabase {...ico} className="ico lg" />} title="No such database">
          That database doesn't exist in this project, or you don't have access to it.
        </Empty>
      </>
    );
  }
  return (
    <>
      <DbSidebar slug={slug} db={db} kind={meta.data.kind} version={meta.data.version} />
      <DatabaseDetailView>
        <Outlet key={`${slug}/${db}`} />
      </DatabaseDetailView>
    </>
  );
}

// A section route's component: reads the database and the caller's role, then renders the page.
export function DatabaseSection({ section }: { section: DbSection }) {
  const { slug, db } = useParams({ strict: false }) as { slug: string; db: string };
  const access = useProjectAccess(slug);
  const meta = useQuery(dbMetaQuery(slug, db));
  const search = useSearch({ strict: false }) as { from?: string; to?: string };
  const navigate = useNavigate();
  if (!meta.data || access.loading) return <Skeleton w="100%" h={160} />;
  const action = DB_NAV.find((i) => i.seg === section)?.action;
  return (
    <DbSectionView
      section={section}
      slug={slug}
      db={db}
      meta={meta.data}
      allowed={!action || access.can(action)}
      needs={action ? access.needs(action) : undefined}
      canWrite={access.can("database.write")}
      canLogs={access.can("database.logs")}
      dump={
        access.can("database.dump") &&
        meta.data.kind === "postgres" &&
        meta.data.status === "ready" ? (
          <DatabaseDump slug={slug} db={db} />
        ) : undefined
      }
      onOpenConsole={() =>
        void navigate({ to: "/projects/$slug/databases/$db/console", params: { slug, db } })
      }
      from={section === "logs" ? search.from : undefined}
      to={section === "logs" ? search.to : undefined}
    />
  );
}
