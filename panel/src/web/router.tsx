import { IconFolderOff, IconLock } from "@tabler/icons-react";
import { type QueryClient, useQuery } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRouteWithContext,
  createRoute,
  createRouter,
  isRedirect,
  Navigate,
  Outlet,
  type RouterHistory,
  redirect,
  useParams,
} from "@tanstack/react-router";
import { z } from "zod";
import { AppShell } from "./components/AppShell";
import { SectionGate } from "./components/SectionGate";
import { AppSidebar, ProjectSidebar } from "./components/Sidebars";
import { Empty, ErrorBanner, ico } from "./components/ui";
import { useProjectAccess } from "./lib/access";
import { ApiFailure } from "./lib/errors";
import { instanceQuery } from "./lib/instance";
import { type DbSection, kindGuard, PROJECT_NAV, resolveDbSection } from "./lib/nav";
import { appQuery, buildsQuery, dbMetaQuery, meQuery, projectMeQuery } from "./lib/queries";
import { Access } from "./routes/Access";
import { Account } from "./routes/Account";
import { AppDetail } from "./routes/AppDetail";
import { AppEnv } from "./routes/AppEnv";
import { AppLogs } from "./routes/AppLogs";
import { AppMetrics } from "./routes/AppMetrics";
import { AppMigrations } from "./routes/AppMigrations";
import { ApprovalDetail } from "./routes/ApprovalDetail";
import { Approvals } from "./routes/Approvals";
import { AppSettings } from "./routes/AppSettings";
import { PlatformAudit, ProjectAudit } from "./routes/AuditLog";
import { BuildDetail } from "./routes/BuildDetail";
import { Builds } from "./routes/Builds";
import { CfAccounts } from "./routes/CfAccounts";
import { CrateDetail } from "./routes/CrateDetail";
import { Crates } from "./routes/Crates";
import { DatabaseDetail, DatabaseSection } from "./routes/DatabaseDetail";
import { Databases } from "./routes/Databases";
import { DeploymentDetail } from "./routes/DeploymentDetail";
import { Deployments } from "./routes/Deployments";
import { Docs } from "./routes/Docs";
import { Domains } from "./routes/Domains";
import { FIRST_DOC } from "./routes/docs/registry";
import { GithubInstalled } from "./routes/GithubInstalled";
import { Members } from "./routes/Members";
import { NewApp } from "./routes/NewApp";
import { NewProject } from "./routes/NewProject";
import { PlatformBackups } from "./routes/PlatformBackups";
import { PlatformOverview } from "./routes/PlatformOverview";
import { ProjectBackups } from "./routes/ProjectBackups";
import { ProjectMigrations } from "./routes/ProjectMigrations";
import { ProjectOverview } from "./routes/ProjectOverview";
import { ProjectSettings } from "./routes/ProjectSettings";
import { Projects } from "./routes/Projects";
import { Refused } from "./routes/Refused";
import { SignIn } from "./routes/SignIn";

// The route tree. Screens live in ./routes; the shell in ./components.
//
// Layouts:
//   shell                      navbar, skip link, <main>; one sidebar at a time inside it
//   /projects/$slug            only the "Project not found" gate, no sidebar
//     sections (pathless)      the project sidebar and the project's own pages
//     /apps/$app               the app sidebar
//     /databases/$db           the database sidebar and header
// Redirects run in `beforeLoad` and need the query cache, so the router has a context.
export type RouterContext = { queryClient: QueryClient };

const rootRoute = createRootRouteWithContext<RouterContext>()({ component: Outlet });

// ---- no shell: sign in and the gate's refusal -------------------------------

const signInRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/signin",
  // `reason=expired` is the expired-session notice. A refusal is /refused, not a reason here.
  validateSearch: z.object({ reason: z.literal("expired").optional().catch(undefined) }),
  component: SignIn,
});

const refusedRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/refused",
  validateSearch: z.object({ error: z.string().optional().catch(undefined) }),
  component: function RefusedPage() {
    const { error } = refusedRoute.useSearch();
    return <Refused error={error} />;
  },
});

// ---- inside the shell -------------------------------------------------------

// Everything below needs a session. A 401 from /api/me sends the user to
// /signin (or /refused) from the query client's error handler.
const shellRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: "shell",
  component: function Shell() {
    const me = useQuery(meQuery);
    // Instance settings (name, app domain) are fetched once, before any page
    // shows a hostname, so nothing flashes a placeholder.
    const inst = useQuery(instanceQuery);
    if (me.isPending || (me.isSuccess && inst.isPending))
      return <div className="app" aria-busy="true" />;
    if (inst.isError && !me.isError) {
      return (
        <main className="main">
          <ErrorBanner error={inst.error} retry={() => void inst.refetch()} />
        </main>
      );
    }
    if (me.isError) {
      // 401s are redirected by the query client; anything else is shown.
      return (
        <main className="main">
          <ErrorBanner error={me.error} retry={() => void me.refetch()} />
        </main>
      );
    }
    return <AppShell />;
  },
});

const indexRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/",
  beforeLoad: () => {
    throw redirect({ to: "/projects" });
  },
});

const projectsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/projects",
  component: Projects,
});

const newProjectRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/projects/new",
  component: NewProject,
});

const accountRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/account",
  component: Account,
});

// Docs: static text, readable by every signed-in user.
const docsIndexRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/docs",
  beforeLoad: () => {
    throw redirect({ to: "/docs/$doc", params: { doc: FIRST_DOC }, replace: true });
  },
});

function DocsPage() {
  const { doc } = useParams({ from: "/shell/docs/$doc" });
  return <Docs slug={doc} />;
}

const docsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/docs/$doc",
  component: DocsPage,
});

// Platform admin. The API enforces it; the page only explains the refusal.
function PlatformAdminOnly({ children }: { children: React.ReactNode }) {
  const me = useQuery(meQuery);
  if (!me.data?.isPlatformAdmin) {
    return (
      <Empty icon={<IconLock {...ico} className="ico lg" />} title="You can't open this page">
        It's for platform admins.
      </Empty>
    );
  }
  return <>{children}</>;
}

const accessRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/admin/access",
  component: () => (
    <PlatformAdminOnly>
      <Access />
    </PlatformAdminOnly>
  ),
});

const platformAuditRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/admin/audit",
  component: () => (
    <PlatformAdminOnly>
      <PlatformAudit />
    </PlatformAdminOnly>
  ),
});

const platformOverviewRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/admin/platform",
  component: () => (
    <PlatformAdminOnly>
      <PlatformOverview />
    </PlatformAdminOnly>
  ),
});

const platformBackupsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/admin/system-backup",
  component: () => (
    <PlatformAdminOnly>
      <PlatformBackups />
    </PlatformAdminOnly>
  ),
});

// ---- a project --------------------------------------------------------------

const projectRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/projects/$slug",
  component: function ProjectLayout() {
    const { slug } = useParams({ from: "/shell/projects/$slug" });
    const { error } = useProjectAccess(slug);
    if (error) {
      return (
        <Empty icon={<IconFolderOff {...ico} className="ico lg" />} title="Project not found">
          It doesn't exist, or you aren't a member.
        </Empty>
      );
    }
    return <Outlet />;
  },
});

type Slug = { slug: string };

function withSlug<P extends Slug>(C: (p: P) => React.ReactNode) {
  return function Page() {
    const { slug } = useParams({ strict: false }) as { slug: string };
    return <C {...({ slug } as P)} />;
  };
}

// A project section behind a role: the same lock and reason as its sidebar item, also for a
// typed URL (the API refuses either way). The action comes from the nav table.
function gated<P extends Slug>(id: string, C: (p: P) => React.ReactNode) {
  const item = PROJECT_NAV.find((i) => i.id === id);
  return function GatedPage() {
    const { slug } = useParams({ strict: false }) as { slug: string };
    const access = useProjectAccess(slug);
    const action = item?.action;
    return (
      <SectionGate
        allowed={!action || access.can(action)}
        loading={access.loading}
        title={item?.label ?? id}
        needs={action ? access.needs(action) : undefined}
      >
        <C {...({ slug } as P)} />
      </SectionGate>
    );
  };
}

// The project's own pages sit in a pathless layout that owns the project sidebar. App and
// database layouts are its siblings, so two sidebars are never on screen.
const sectionsRoute = createRoute({
  getParentRoute: () => projectRoute,
  id: "sections",
  component: function ProjectSections() {
    const { slug } = useParams({ strict: false }) as { slug: string };
    return (
      <>
        <ProjectSidebar slug={slug} />
        <Outlet />
      </>
    );
  },
});

const projectIndexRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/",
  component: withSlug(ProjectOverview),
});
const newAppRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/apps/new",
  component: withSlug(NewApp),
});
const projectMigrationsRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/migrations",
  component: withSlug(ProjectMigrations),
});
const approvalsRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/approvals",
  component: withSlug(Approvals),
});
const approvalRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/approvals/$id",
  component: function ApprovalPage() {
    const { slug, id } = useParams({ strict: false }) as { slug: string; id: string };
    return <ApprovalDetail slug={slug} id={id} />;
  },
});
const databasesRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/databases",
  component: gated("databases", Databases),
});
const cratesRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/crates",
  component: gated("crates", Crates),
});
const crateRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/crates/$crate",
  component: gated("crates", CrateDetail),
});
const backupsRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/backups",
  component: gated("backups", ProjectBackups),
});
const membersRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/members",
  component: gated("members", Members),
});
const projectAuditRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/audit",
  component: gated("audit", ProjectAudit),
});
const cloudflareRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/cloudflare",
  component: gated("cloudflare", CfAccounts),
});
const projectSettingsRoute = createRoute({
  getParentRoute: () => sectionsRoute,
  path: "/settings",
  component: withSlug(ProjectSettings),
});

// ---- an app ------------------------------------------------------------------

type AppParams = { slug: string; app: string };
const useAppParams = () => useParams({ strict: false }) as AppParams;

const appRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/apps/$app",
  component: function AppLayout() {
    const { slug, app } = useAppParams();
    const a = useQuery(appQuery(slug, app));
    if (a.error instanceof ApiFailure && a.error.status === 404) {
      return (
        <Empty icon={<IconFolderOff {...ico} className="ico lg" />} title="App not found">
          It doesn't exist in this project, or you don't have access to it.
        </Empty>
      );
    }
    return (
      <>
        <AppSidebar slug={slug} app={app} />
        <Outlet key={`${slug}/${app}`} />
      </>
    );
  },
});
const appIndexRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/",
  component: function AppIndex() {
    const { slug, app } = useAppParams();
    return <AppDetail slug={slug} app={app} />;
  },
});
const deploymentsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/deployments",
  component: function DeploymentsPage() {
    const { slug, app } = useAppParams();
    return <Deployments slug={slug} app={app} />;
  },
});
const deploymentRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/deployments/$id",
  component: function DeploymentPage() {
    const { slug, app, id } = useParams({ strict: false }) as AppParams & { id: string };
    return <DeploymentDetail key={id} slug={slug} app={app} id={id} />;
  },
});

// The builds list: start, stop, and a row per build.
const buildsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/builds",
  component: function BuildsPage() {
    const { slug, app } = useAppParams();
    return <Builds slug={slug} app={app} />;
  },
});
// /build redirects to the builds list.
const buildLatestRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/build",
  beforeLoad: ({ params }) => {
    throw redirect({
      to: "/projects/$slug/apps/$app/builds",
      params: { slug: params.slug, app: params.app },
      replace: true,
    });
  },
});
const buildRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/builds/$id",
  component: function BuildPage() {
    const { slug, app, id } = useParams({ strict: false }) as AppParams & { id: string };
    return <BuildDetail key={id} slug={slug} app={app} id={id} />;
  },
});

// obs: runtime logs and metrics.
const appLogsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/logs",
  validateSearch: z.object({
    from: z.string().max(40).optional().catch(undefined),
    to: z.string().max(40).optional().catch(undefined),
  }),
  component: function AppLogsPage() {
    const { slug, app } = useAppParams();
    const { from, to } = appLogsRoute.useSearch();
    return <AppLogs slug={slug} app={app} from={from} to={to} />;
  },
});
const appMetricsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/metrics",
  component: function AppMetricsPage() {
    const { slug, app } = useAppParams();
    return <AppMetrics slug={slug} app={app} />;
  },
});
const appEnvRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/env",
  component: function AppEnvPage() {
    const { slug, app } = useAppParams();
    return <AppEnv slug={slug} app={app} />;
  },
});
const appDomainsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/domains",
  component: function AppDomainsPage() {
    const { slug, app } = useAppParams();
    return <Domains slug={slug} app={app} />;
  },
});
// Release runs, applied migrations, snapshots and the two rollback actions.
const appMigrationsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/migrations",
  component: function AppMigrationsPage() {
    const { slug, app } = useAppParams();
    return <AppMigrations slug={slug} app={app} />;
  },
});
const appSettingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: "/settings",
  component: function AppSettingsPage() {
    const { slug, app } = useAppParams();
    return <AppSettings slug={slug} app={app} />;
  },
});

// ---- a database --------------------------------------------------------------

const databaseRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/databases/$db",
  component: DatabaseDetail,
});

type DbParams = { slug: string; db: string };

// What the database is, or undefined when that can't be told (no such database, a failed
// request): the caller then does not redirect and the layout shows the problem.
async function dbMetaOf(qc: QueryClient, p: DbParams) {
  try {
    return (await qc.ensureQueryData(dbMetaQuery(p.slug, p.db))) ?? undefined;
  } catch {
    return undefined;
  }
}

async function canReadDb(qc: QueryClient, slug: string): Promise<boolean | undefined> {
  try {
    const me = await qc.ensureQueryData(projectMeQuery(slug));
    return (me.actions as readonly string[]).includes("database.read");
  } catch {
    return undefined;
  }
}

const dbSectionPath = (section: DbSection) =>
  `/projects/$slug/databases/$db/${section}` as "/projects/$slug/databases/$db/tables";

// The old `?tab=` URL and the bare database URL: one hop, replacing the entry, to the section
// the kind has (and for a caller who can't read, to Metrics). Only the logs window survives.
const databaseIndexRoute = createRoute({
  getParentRoute: () => databaseRoute,
  path: "/",
  validateSearch: z.object({
    tab: z.string().optional().catch(undefined),
    from: z.string().max(40).optional().catch(undefined),
    to: z.string().max(40).optional().catch(undefined),
  }),
  beforeLoad: async ({ context, params, search }) => {
    const meta = await dbMetaOf(context.queryClient, params);
    if (!meta) return;
    const canRead = await canReadDb(context.queryClient, params.slug);
    const section = resolveDbSection({ tab: search.tab, kind: meta.kind, canRead });
    throw redirect({
      to: dbSectionPath(section),
      params,
      search: section === "logs" ? { from: search.from, to: search.to } : undefined,
      replace: true,
    } as never);
  },
});

// A section typed in the URL that the kind lacks (/keys on Postgres, /tables on Redis).
function dbSectionRoute(section: DbSection, withWindow = false) {
  return createRoute({
    getParentRoute: () => databaseRoute,
    path: `/${section}`,
    ...(withWindow
      ? {
          validateSearch: z.object({
            from: z.string().max(40).optional().catch(undefined),
            to: z.string().max(40).optional().catch(undefined),
          }),
        }
      : {}),
    beforeLoad: async ({ context, params }) => {
      const meta = await dbMetaOf(context.queryClient, params);
      const to = meta && kindGuard(section, meta.kind);
      if (to) throw redirect({ to: dbSectionPath(to), params, replace: true } as never);
    },
    component: () => <DatabaseSection section={section} />,
  });
}

// The GitHub App's Setup URL: returns the user to the new-app page.
const githubInstalledRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/github/installed",
  component: GithubInstalled,
});

export const routeTree = rootRoute.addChildren([
  signInRoute,
  refusedRoute,
  shellRoute.addChildren([
    indexRoute,
    projectsRoute,
    newProjectRoute,
    accountRoute,
    docsIndexRoute,
    docsRoute,
    accessRoute,
    platformAuditRoute,
    platformOverviewRoute,
    platformBackupsRoute,
    githubInstalledRoute,
    projectRoute.addChildren([
      sectionsRoute.addChildren([
        projectIndexRoute,
        newAppRoute,
        approvalsRoute,
        approvalRoute,
        projectMigrationsRoute,
        databasesRoute,
        cratesRoute,
        crateRoute,
        backupsRoute,
        membersRoute,
        projectAuditRoute,
        cloudflareRoute,
        projectSettingsRoute,
      ]),
      appRoute.addChildren([
        appIndexRoute,
        deploymentsRoute,
        deploymentRoute,
        appMigrationsRoute,
        buildLatestRoute,
        buildsRoute,
        buildRoute,
        appLogsRoute,
        appMetricsRoute,
        appEnvRoute,
        appDomainsRoute,
        appSettingsRoute,
      ]),
      databaseRoute.addChildren([
        databaseIndexRoute,
        dbSectionRoute("tables"),
        dbSectionRoute("console"),
        dbSectionRoute("keys"),
        dbSectionRoute("access"),
        dbSectionRoute("connect"),
        dbSectionRoute("logs", true),
        dbSectionRoute("metrics"),
        dbSectionRoute("backups"),
      ]),
    ]),
  ]),
]);

// A fresh router per call: the app makes one, tests make one per case (memory history).
// The real queryClient reaches the router through <RouterProvider context>.
export function makeRouter(
  opts: {
    history?: RouterHistory;
    queryClient?: QueryClient;
    isServer?: boolean;
    scrollRestoration?: boolean;
    origin?: string;
  } = {},
) {
  return createRouter({
    isServer: opts.isServer,
    origin: opts.origin,
    routeTree,
    history: opts.history,
    context: { queryClient: opts.queryClient as QueryClient },
    scrollRestoration: opts.scrollRestoration ?? true,
    defaultNotFoundComponent: () => (
      <Empty icon={<IconFolderOff {...ico} className="ico lg" />} title="Page not found">
        Nothing lives at this address.
      </Empty>
    ),
  });
}

export const router = makeRouter();
export { createMemoryHistory };

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
