import { IconDatabase, IconFolder } from "@tabler/icons-react";
import { type UseQueryOptions, useQuery } from "@tanstack/react-query";
import { useRouterState } from "@tanstack/react-router";
import { useProjectAccess } from "../lib/access";
import { useAppHost } from "../lib/instance";
import { APP_NAV, type DbKind, dbNav, PROJECT_NAV } from "../lib/nav";
import {
  appQuery,
  changesQuery,
  cratesQuery,
  databasesQuery,
  deploymentsQuery,
  membersQuery,
} from "../lib/queries";
import { DeploymentStatus } from "./Deployment";
import { Sidebar } from "./Sidebar";
import { ico } from "./ui";

const enc = encodeURIComponent;

// A badge shows only what is already in the cache: `enabled: false` reads, never fetches.
function useCached<T>(opts: UseQueryOptions<T, Error, T, string[]>): T | undefined {
  return useQuery({ ...opts, enabled: false }).data;
}

export function ProjectSidebar({ slug }: { slug: string }) {
  const access = useProjectAccess(slug);
  const dbs = useCached(databasesQuery(slug));
  const crates = useCached(cratesQuery(slug));
  const members = useCached(membersQuery(slug));
  // The one count that is fetched: requests waiting for a decision (shared with the banner).
  const waiting = useQuery({ ...changesQuery(slug, "pending"), enabled: slug !== "" }).data;
  const pending = waiting?.changes.length;
  return (
    <Sidebar
      label="Project sections"
      base={`/projects/${enc(slug)}`}
      items={PROJECT_NAV}
      back={{ href: "/projects", label: "Projects" }}
      title={
        <>
          <IconFolder {...ico} />
          <span className="nm">{access.project?.name ?? slug}</span>
        </>
      }
      sub={slug}
      counts={{
        databases: dbs?.databases.length,
        crates: crates?.crates.length,
        members: members?.members.length,
        approvals: pending ? pending : undefined,
      }}
      access={access}
    />
  );
}

export function AppSidebar({ slug, app }: { slug: string; app: string }) {
  const a = useQuery(appQuery(slug, app)).data;
  const host = useAppHost();
  const deployments = useCached(deploymentsQuery(slug, app));
  return (
    <Sidebar
      label="App sections"
      base={`/projects/${enc(slug)}/apps/${enc(app)}`}
      items={APP_NAV}
      back={{ href: `/projects/${enc(slug)}`, label: slug }}
      title={<span className="nm">{app}</span>}
      status={a ? <DeploymentStatus status={a.currentDeployment?.status} /> : undefined}
      sub={host(app)}
      counts={{ deployments: deployments?.deployments.length }}
    />
  );
}

export function DbSidebar({
  slug,
  db,
  kind,
  version,
}: {
  slug: string;
  db: string;
  kind: DbKind;
  version?: string | null;
}) {
  const access = useProjectAccess(slug);
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const onTables = pathname.replace(/\/+$/, "").endsWith(`/databases/${enc(db)}/tables`);
  return (
    <Sidebar
      label="Database sections"
      base={`/projects/${enc(slug)}/databases/${enc(db)}`}
      items={dbNav(kind)}
      back={{ href: `/projects/${enc(slug)}/databases`, label: "Databases" }}
      title={
        <>
          <IconDatabase {...ico} />
          <span className="nm">{db}</span>
        </>
      }
      sub={`${kind}${version ? ` ${version}` : ""}`}
      access={access}
      autoCollapse={onTables}
    />
  );
}

/** The sidebar while the database kind is still loading: the same frame, no items. */
export function DbSidebarLoading({ slug, db }: { slug: string; db: string }) {
  return (
    <Sidebar
      label="Database sections"
      base={`/projects/${enc(slug)}/databases/${enc(db)}`}
      items={[]}
      back={{ href: `/projects/${enc(slug)}/databases`, label: "Databases" }}
      title={
        <>
          <IconDatabase {...ico} />
          <span className="nm">{db}</span>
        </>
      }
    />
  );
}
