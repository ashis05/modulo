import type { ObsMetricsResult } from "@shared/contracts";
import {
  infiniteQueryOptions,
  queryOptions,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { useEffect } from "react";
import { api, unwrap } from "./api";
import { ApiFailure, errorMessage } from "./errors";
import { type CrashRow, type ObsTarget, obsBase } from "./obs";
import { runObsQuery } from "./obsRequest";

export const meQuery = queryOptions({
  queryKey: ["me"],
  queryFn: () => unwrap(api.me.$get()),
  staleTime: 60_000,
});

export const mySessionsQuery = queryOptions({
  queryKey: ["me", "sessions"],
  queryFn: () => unwrap(api.me.sessions.$get()),
});

export const projectsQuery = queryOptions({
  queryKey: ["projects"],
  queryFn: () => unwrap(api.projects.$get()),
});

export const projectQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug],
    queryFn: () => unwrap(api.projects[":slug"].$get({ param: { slug } })),
  });

// What the caller may do in a project. It only drives disabled buttons.
export const projectMeQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "me"],
    queryFn: () => unwrap(api.projects[":slug"].me.$get({ param: { slug } })),
  });

export const membersQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "members"],
    queryFn: () => unwrap(api.projects[":slug"].members.$get({ param: { slug } })),
  });

export const invitesQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "invites"],
    queryFn: () => unwrap(api.projects[":slug"].invites.$get({ param: { slug } })),
  });

export const accessRulesQuery = queryOptions({
  queryKey: ["admin", "access-rules"],
  queryFn: () => unwrap(api.admin["access-rules"].$get()),
});

export const platformUsersQuery = queryOptions({
  queryKey: ["admin", "users"],
  queryFn: () => unwrap(api.admin.users.$get()),
});

export const useMe = () => useQuery(meQuery);

// ---- apps and builds ----------------------------------------------------------

export const appsQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps"],
    queryFn: () => unwrap(api.projects[":slug"].apps.$get({ param: { slug } })),
    // Keep the list's status dots fresh while something is building.
    refetchInterval: (q) =>
      q.state.data?.apps.some((a) => isActive(a.latestBuild?.status)) ? 3000 : false,
  });

export const appQuery = (slug: string, app: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps", app],
    queryFn: () => unwrap(api.projects[":slug"].apps[":app"].$get({ param: { slug, app } })),
  });

export const isActive = (status: string | undefined) => status === "queued" || status === "running";

export const buildsQuery = (slug: string, app: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps", app, "builds"],
    queryFn: () => unwrap(api.projects[":slug"].apps[":app"].builds.$get({ param: { slug, app } })),
    // Plain polling while any build is queued or running.
    refetchInterval: (q) => (q.state.data?.builds.some((b) => isActive(b.status)) ? 3000 : false),
  });

export const buildQuery = (slug: string, app: string, id: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps", app, "builds", id],
    queryFn: () =>
      unwrap(api.projects[":slug"].apps[":app"].builds[":id"].$get({ param: { slug, app, id } })),
    refetchInterval: (q) => (isActive(q.state.data?.status) ? 3000 : false),
  });

export const reposQuery = (slug: string, refresh = false) =>
  queryOptions({
    queryKey: ["project", slug, "github-repos", refresh],
    queryFn: () =>
      unwrap(
        api.projects[":slug"].github.repos.$get({
          param: { slug },
          query: refresh ? { refresh: "1" } : {},
        }),
      ),
    staleTime: 30_000,
    retry: false,
  });

// env ---------------------------------------------------------------------------

// Keys only: the API never sends a value, so the UI can't show one.
export const envQuery = (slug: string, app?: string) =>
  queryOptions({
    queryKey: ["project", slug, ...(app ? ["apps", app] : []), "env"],
    queryFn: async () => {
      if (!app) {
        const r = await unwrap(api.projects[":slug"].env.$get({ param: { slug } }));
        return { ...r, links: [] as never[], crateLinks: [] as never[] };
      }
      // The app form also carries `links`: read-only rows set by databases.
      return unwrap(api.projects[":slug"].apps[":app"].env.$get({ param: { slug, app } }));
    },
  });

// Queues a redeploy of the live image with the current env (no navigation, so
// callers can redeploy several apps in a row).
export async function redeployApp(slug: string, app: string): Promise<void> {
  await unwrap(
    api.projects[":slug"].apps[":app"].deployments.$post({
      param: { slug, app },
      json: { action: "redeploy" },
    }),
  );
}

// deployments

const inFlight = (status: string | undefined) => status === "queued" || status === "deploying";

export const deploymentsQuery = (slug: string, app: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps", app, "deployments"],
    queryFn: () =>
      unwrap(api.projects[":slug"].apps[":app"].deployments.$get({ param: { slug, app } })),
    refetchInterval: (q) =>
      q.state.data?.deployments.some((d) => inFlight(d.status)) ? 3000 : false,
  });

export const deploymentQuery = (slug: string, app: string, id: string) =>
  queryOptions({
    queryKey: ["project", slug, "apps", app, "deployments", id],
    queryFn: () =>
      unwrap(
        api.projects[":slug"].apps[":app"].deployments[":id"].$get({ param: { slug, app, id } }),
      ),
    refetchInterval: (q) => (inFlight(q.state.data?.status) ? 3000 : false),
  });

// ---- cloudflare ---------------------------------------------------------------
// cloudflare

export const cfAccountsQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "cloudflare-accounts"],
    queryFn: () => unwrap(api.projects[":slug"]["cloudflare-accounts"].$get({ param: { slug } })),
    // The agent is connecting or disconnecting: watch it.
    refetchInterval: (q) =>
      q.state.data?.accounts.some((a) => a.status === "connecting" || a.status === "disconnecting")
        ? 4000
        : false,
  });

// crates -------------------------------------------------------------------------
// No key or secret ever comes back: the API sends names, sizes, statuses and the
// non-secret "use it from code" values only.

const listCrates = (slug: string) => unwrap(api.projects[":slug"].crates.$get({ param: { slug } }));
export type CratesData = Awaited<ReturnType<typeof listCrates>>;
export type CrateRow = CratesData["crates"][number];
export type CrateLinkRow = CrateRow["links"][number];

const isBusyCrate = (s: string) => s === "creating" || s === "deleting";

export const cratesQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "crates"],
    queryFn: () => listCrates(slug),
    refetchInterval: (q) =>
      q.state.data?.crates.some(
        (c) =>
          isBusyCrate(c.status) ||
          c.links.some((l) => l.status === "pending" || l.status === "revoking"),
      )
        ? 3000
        : false,
  });

export const crateQuery = (slug: string, crate: string) =>
  queryOptions({
    queryKey: ["project", slug, "crates", crate],
    queryFn: () => unwrap(api.projects[":slug"].crates[":crate"].$get({ param: { slug, crate } })),
    refetchInterval: (q) =>
      q.state.data &&
      (isBusyCrate(q.state.data.status) ||
        q.state.data.links.some((l) => l.status === "pending" || l.status === "revoking"))
        ? 3000
        : false,
  });

export const crateOptionsQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "crates", "options"],
    queryFn: () => unwrap(api.projects[":slug"].crates.options.$get({ param: { slug } })),
    staleTime: 5 * 60_000,
    retry: false,
  });

// databases ---------------------------------------------------------------------
// Never holds a password or URL: the API never returns one, so there is nothing
// to cache. The types come from the server's own response (hc), not from casts.

type ListBody = Awaited<ReturnType<typeof listDatabases>>;
const listDatabases = (slug: string) =>
  unwrap(api.projects[":slug"].databases.$get({ param: { slug } }));
export type DatabasesData = ListBody;
export type DatabaseRow = ListBody["databases"][number];
export type DatabaseLinkRow = DatabaseRow["links"][number];

const loadOptions = (slug: string) =>
  unwrap(api.projects[":slug"].databases.options.$get({ param: { slug } }));
export type DatabaseOptions = Awaited<ReturnType<typeof loadOptions>>;

const isBusyDb = (s: string) =>
  s === "creating" || s === "restarting" || s === "deleting" || s === "renaming";

export const databasesQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "databases"],
    queryFn: () => listDatabases(slug),
    // The agent is working on a row: watch it.
    refetchInterval: (q) =>
      q.state.data?.databases.some((d) => isBusyDb(d.status)) ? 3000 : false,
  });

export const databaseOptionsQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "databases", "options"],
    queryFn: () => loadOptions(slug),
    staleTime: 5 * 60_000,
    retry: false,
  });

// ---- db-browser ----------------------------------------------------------------
// Only the database's header facts (kind, status, guard). Rows, SQL and results
// never go through TanStack Query: they live in component state (lib/dbRequest.ts)
// so they cannot reach a cache or a persisted copy of one.

export type DbMeta = {
  name: string;
  kind: "postgres" | "redis";
  version: string | null;
  status: string;
  readOnlyGuard: boolean;
};

// The list answer is read defensively: only these fields are used.
export function pickDbMeta(body: unknown, db: string): DbMeta | null {
  const list = (body as { databases?: unknown } | null)?.databases;
  if (!Array.isArray(list)) return null;
  for (const raw of list) {
    const d = raw as Record<string, unknown>;
    if (d.name !== db && d.slug !== db) continue;
    return {
      name: String(d.name ?? d.slug),
      kind: d.kind === "redis" ? "redis" : "postgres",
      version: typeof d.version === "string" ? d.version : null,
      status: typeof d.status === "string" ? d.status : "ready",
      readOnlyGuard: d.readOnlyGuard === true || d.read_only_guard === true,
    };
  }
  return null;
}

export const dbMetaQuery = (slug: string, db: string) =>
  queryOptions({
    queryKey: ["project", slug, "databases", db, "browser-meta"],
    // Only the header facts are kept (no links, no rows).
    queryFn: async () => pickDbMeta(await listDatabases(slug), db),
    refetchInterval: (q) => (q.state.data?.status === "ready" ? false : 4000),
  });

// dbaccess ------------------------------------------------------------------------
// Desktop access. Every call for desktop access is in this block, on the
// typed `hc` client, so a change to those routes breaks this build.
//
// Nothing here ever holds a password or a verifier. The only secret that
// leaves the browser is the sealed blob in `putLogin`'s body; it is built,
// sent and dropped. The DELETE calls answer 202: the agent does the work
// afterwards, so callers poll the state until it changes.

export type {
  AccessLoginView,
  AccessState as DbAccessState,
  AccessWindowView,
} from "@server/routes/dbaccess";

export type AccessLevel = "read" | "write";
export type AgentKey = { keyId: string; publicKey: string };

const accessApi = () => api.projects[":slug"].databases[":db"].access;

export const dbAccessApi = {
  get: (slug: string, db: string) => unwrap(accessApi().$get({ param: { slug, db } })),
  agentKey: (): Promise<AgentKey> => unwrap(api.platform["agent-key"].$get()),
  putLogin: (
    slug: string,
    db: string,
    json: { access: AccessLevel; sealed_verifier: string; key_id: string },
  ) => unwrap(accessApi().login.$put({ param: { slug, db }, json })),
  deleteLogin: (slug: string, db: string, user?: string) =>
    unwrap(accessApi().login.$delete({ param: { slug, db }, query: { user } })),
  openWindow: (slug: string, db: string, ttlMinutes: number) =>
    unwrap(accessApi().windows.$post({ param: { slug, db }, json: { ttl_minutes: ttlMinutes } })),
  closeWindow: (slug: string, db: string, wid: string) =>
    unwrap(accessApi().windows[":wid"].$delete({ param: { slug, db, wid } })),
};

// Plain words for the desktop access codes. A 403 carries the role that is needed.
const ACCESS_MESSAGES: Record<string, string> = {
  not_configured: "Desktop access isn't set up on this server yet.",
  agent_key_missing:
    "The agent hasn't published its key yet, so a login can't be made. Try again shortly.",
  login_not_ready: "Your login isn't ready yet. Wait until it shows as ready, then try again.",
  not_ready: "The database isn't ready yet. Wait until it is running.",
  key_changed: "The server's key changed while you were working. Press the button again to retry.",
  removing: "Your login is being removed. Wait a moment, then create it again.",
};

export function accessErrorMessage(err: unknown): string {
  if (err instanceof ApiFailure) {
    if (err.status === 403 && typeof err.body.needs === "string") {
      return `That needs the ${err.body.needs} role.`;
    }
    const m = ACCESS_MESSAGES[err.code];
    if (m) return m;
  }
  return errorMessage(err);
}

// The DELETE calls answer 202 and the agent finishes afterwards: refetch every
// 1.5 s while `active` (a caller-derived "the old state is still showing"), and
// give up after 90 s so a stopped agent doesn't poll forever.
export function useRefetchWhile(slug: string, db: string, active: boolean) {
  const qc = useQueryClient();
  useEffect(() => {
    if (!active) return;
    const key = dbAccessQuery(slug, db).queryKey;
    const t = setInterval(() => void qc.invalidateQueries({ queryKey: key }), 1500);
    const stop = setTimeout(() => clearInterval(t), 90_000);
    return () => {
      clearInterval(t);
      clearTimeout(stop);
    };
  }, [active, qc, slug, db]);
}

// Watch the row while the agent is working on it (login pending, window
// requested); otherwise a slow refresh keeps the state honest.
export const dbAccessQuery = (slug: string, db: string) =>
  queryOptions({
    queryKey: ["project", slug, "databases", db, "access"],
    queryFn: () => dbAccessApi.get(slug, db),
    refetchInterval: (q) => {
      const d = q.state.data;
      if (d?.login?.status === "pending" || d?.window?.status === "requested") return 1500;
      return d?.window?.status === "open" ? 15_000 : 30_000;
    },
    retry: false,
  });

// obs -----------------------------------------------------------------------------
// Crashes and metrics for an app or a managed database. Log lines never
// go through TanStack Query (see components/obs). `lastLines` comes only to
// holders of logs.view (apps) or database.logs (databases).

export type CrashPage = { crashes: CrashRow[]; linesVisible: boolean; nextCursor: number | null };

async function fetchCrashes(t: ObsTarget, cursor: number | undefined): Promise<CrashPage> {
  const query = cursor === undefined ? {} : { cursor: String(cursor) };
  const page =
    t.kind === "app"
      ? await unwrap(
          api.projects[":slug"].apps[":app"].crashes.$get({
            param: { slug: t.slug, app: t.name },
            // the route's zod coerce input is `unknown`, which hc leaves out of its types
            query,
          } as { param: { slug: string; app: string } }),
        )
      : await unwrap(
          api.projects[":slug"].databases[":db"].crashes.$get({
            param: { slug: t.slug, db: t.name },
            query,
          } as { param: { slug: string; db: string } }),
        );
  return page as unknown as CrashPage;
}

const obsKey = (t: ObsTarget) => [
  "project",
  t.slug,
  t.kind === "app" ? "apps" : "databases",
  t.name,
  "obs",
];

export const crashesQuery = (t: ObsTarget) =>
  infiniteQueryOptions({
    queryKey: [...obsKey(t), "crashes"],
    queryFn: ({ pageParam }) => fetchCrashes(t, pageParam),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.nextCursor ?? undefined,
    staleTime: 15_000,
  });

export const METRICS_REFRESH_MS = 30_000;

// Refresh while the tab is visible; a hidden tab asks for nothing.
export const metricsRefetchMs = (visible: boolean): number | false =>
  visible ? METRICS_REFRESH_MS : false;

export const metricsQuery = (t: ObsTarget, range: string) =>
  queryOptions({
    queryKey: [...obsKey(t), "metrics", range],
    queryFn: ({ signal }) =>
      runObsQuery<ObsMetricsResult>(obsBase(t), "metrics", { range }, signal),
    // An answer is delivered once: never retry, and leave refresh to the interval.
    retry: false,
    staleTime: 15_000,
    refetchInterval: () =>
      metricsRefetchMs(typeof document === "undefined" || document.visibilityState === "visible"),
  });

// platform ------------------------------------------------------------------------
// The platform overview (platform admins only; the API refuses anyone else).
// The heartbeat should feel live, so it refetches every 15 seconds.

export const platformQuery = queryOptions({
  queryKey: ["admin", "platform"],
  queryFn: () => unwrap(api.admin.platform.$get()),
  refetchInterval: 15_000,
});

// Is the agent heartbeat fresh? Nothing else. For the live Logs page ("agent offline").
export const AGENT_HEALTH_REFRESH_MS = 20_000;
export const agentHealthQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "agent-health"],
    queryFn: () => unwrap(api.projects[":slug"]["agent-health"].$get({ param: { slug } })),
    refetchInterval: AGENT_HEALTH_REFRESH_MS,
  });

// Poll only while the page is waiting on the agent AND the tab is visible.
export const agentHealthRefetchMs = (waiting: boolean, visible: boolean): number | false =>
  waiting && visible ? AGENT_HEALTH_REFRESH_MS : false;

// Is the agent online? `undefined` until known, and always while `waiting` is false
// (nothing is fetched or polled then).
export function useAgentOnline(slug: string, waiting: boolean): boolean | undefined {
  const q = useQuery({
    ...agentHealthQuery(slug),
    enabled: waiting,
    refetchInterval: () =>
      agentHealthRefetchMs(
        waiting,
        typeof document === "undefined" || document.visibilityState === "visible",
      ),
  });
  return waiting ? q.data?.online : undefined;
}

// ---- change requests and connected repos ---------------------------------------------------------

export const changesQuery = (slug: string, status?: ChangeStatus) =>
  queryOptions({
    queryKey: ["project", slug, "changes", status ?? "all"],
    queryFn: () =>
      unwrap(
        api.projects[":slug"].changes.$get({
          param: { slug },
          query: status ? { status } : {},
        }),
      ),
    // A request that is being applied moves on its own; a waiting one changes when someone pushes.
    refetchInterval: (q) =>
      q.state.data?.changes.some((c) => c.status === "applying" || c.status === "pending")
        ? 5000
        : false,
  });

export const changeQuery = (slug: string, id: string) =>
  queryOptions({
    queryKey: ["project", slug, "changes", "one", id],
    queryFn: () => unwrap(api.projects[":slug"].changes[":id"].$get({ param: { slug, id } })),
    refetchInterval: (q) => (q.state.data?.change.status === "applying" ? 2500 : false),
  });

export const configSourcesQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "config-sources"],
    queryFn: () => unwrap(api.projects[":slug"]["config-sources"].$get({ param: { slug } })),
    // The first read of a newly connected repo lands a moment after connecting.
    refetchInterval: (q) =>
      q.state.data?.sources.some((s) => s.status === "waiting") ? 3000 : false,
  });

export type ChangeStatus =
  | "pending"
  | "applying"
  | "applied"
  | "rejected"
  | "superseded"
  | "failed";
