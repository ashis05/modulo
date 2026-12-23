import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query";
import { api, unwrap } from "./api";
import { ApiFailure } from "./errors";

// Data and wording for the Migrations pages. Runs, snapshots and the two rollback
// actions come from routes/releases.ts. Nothing here ever holds command output or a secret:
// the API sends fixed codes, and the log is read only for people who can see deployment logs.

export type RunKind = "release" | "rollback_command" | "restore";
export type RunStatus =
  | "queued"
  | "running"
  | "succeeded"
  | "failed"
  | "timed_out"
  | "cancelled"
  | "skipped";

export const isRunning = (status: string | undefined | null) =>
  status === "queued" || status === "running";

export const KIND_LABEL: Record<string, string> = {
  release: "Release",
  rollback_command: "Undo migration",
  restore: "Restore database",
};
export const kindLabel = (kind: string) => KIND_LABEL[kind] ?? kind;

// Fixed codes from contracts/release.go, in words. An unknown code is never shown raw.
const ERROR_TEXT: Record<string, string> = {
  command_failed: "The command exited with an error.",
  timed_out: "The command did not finish in time and was stopped.",
  not_started: "The command could not start. The image may have no /bin/sh.",
  cancelled: "It was cancelled before it finished.",
  interrupted: "The agent stopped while it was running.",
  snapshot_failed: "A copy of the database could not be saved first, so nothing ran.",
  no_command: "The app has no command for this.",
  no_snapshot: "The snapshot is gone, was removed or is not ready.",
  snapshot_corrupt: "The snapshot file does not match what was saved, so it was not used.",
  key_mismatch: "The snapshot was saved with a key the agent no longer has.",
  pg_major: "The database is a different Postgres version than the snapshot.",
  safety_copy: "A safety copy of the current data could not be saved, so nothing was restored.",
  restore_failed: "The restore failed. The data that was there before is still in place.",
  busy: "A deploy or another action of this app was running.",
  not_allowed: "The person who asked no longer has the role for this.",
  not_found: "The app, database or snapshot was not as the request said.",
  not_live: "Nothing from this app is live right now, so there is nothing to undo.",
  db_in_use:
    "Something was still connected to the database, so nothing was restored. Try again in a moment.",
  app_start_failed:
    "The restore finished, but an app that was stopped for it did not start again. Start it from the app page.",
  foreign_objects:
    "The database has objects the app's role doesn't own, so it can't be restored safely.",
  command_changed: "The rollback command changed after this was requested.",
  db_locked: "The database was locked, so no snapshot could be taken.",
  internal: "Something went wrong on the server.",
};
export const runErrorText = (code: string | null | undefined) =>
  code ? (ERROR_TEXT[code] ?? "It failed.") : null;

const STATUS_LABEL: Record<string, string> = {
  queued: "Queued",
  running: "Running",
  succeeded: "Succeeded",
  failed: "Failed",
  timed_out: "Timed out",
  cancelled: "Cancelled",
  skipped: "Skipped",
};
const STATUS_SHAPE: Record<string, string> = {
  queued: "queued",
  running: "building",
  succeeded: "ready",
  failed: "failed",
  timed_out: "failed",
  cancelled: "cancelled",
  skipped: "cancelled",
};
export const runStatusLabel = (s: string) => STATUS_LABEL[s] ?? s;
export const runStatusShape = (s: string) => STATUS_SHAPE[s] ?? "queued";

/** 1536 -> "1.5 KB". Sizes of the stored snapshot file. */
export function formatBytes(n: number | null | undefined): string {
  if (n === null || n === undefined || !Number.isFinite(n) || n < 0) return "unknown size";
  const units = ["B", "KB", "MB", "GB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${i === 0 || v >= 10 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

// Words for the codes the new routes answer with.
export const ACTION_ERRORS: Record<string, string> = {
  wrong_name: "The name you typed doesn't match the app.",
  no_rollback_command: "This app has no rollback command. Set one in the app's settings first.",
  not_live: "Nothing from this app is live right now, so there is nothing to undo.",
  deploy_in_progress: "A build or deploy of this app is running. Wait for it to finish.",
  action_in_progress: "Another undo or restore of this app is already waiting or running.",
  snapshot_gone: "That snapshot is gone or not ready, so it can't be restored.",
  database_not_linked: "That snapshot is of a database that is no longer linked to this app.",
  request_pending:
    "A restore for this app is already waiting for an admin. Wait for the answer, or ask them to reject it.",
  too_many_pending_requests: "There are too many requests waiting. Wait for an admin to answer.",
  no_database: "This app has no Postgres database linked.",
  db_unreachable: "modulo can't reach the database. It may be starting or restarting.",
  unreadable: "The database answered with something modulo could not read.",
};

// ---- queries ---------------------------------------------------------------------------------

const base = (slug: string, app: string) => ["project", slug, "apps", app, "releases"];

export const releasesQuery = (slug: string, app: string) =>
  infiniteQueryOptions({
    queryKey: [...base(slug, app), "runs"],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      unwrap(
        api.projects[":slug"].apps[":app"].releases.$get({
          param: { slug, app },
          query: { limit: "50", ...(pageParam ? { before: pageParam } : {}) },
        }),
      ),
    getNextPageParam: (last) => last.next ?? undefined,
    // Plain polling while a run is queued or running.
    refetchInterval: (q) =>
      q.state.data?.pages.some((p) => p.runs.some((r) => isRunning(r.status))) ? 3000 : false,
  });

export const releaseStateQuery = (slug: string, app: string) =>
  queryOptions({
    queryKey: [...base(slug, app), "state"],
    queryFn: () =>
      unwrap(api.projects[":slug"].apps[":app"]["release-state"].$get({ param: { slug, app } })),
    refetchInterval: (q) => (q.state.data?.action ? 3000 : false),
  });

export const snapshotsQuery = (slug: string, app: string) =>
  queryOptions({
    queryKey: [...base(slug, app), "snapshots"],
    queryFn: () =>
      unwrap(api.projects[":slug"].apps[":app"].snapshots.$get({ param: { slug, app } })),
  });

export const projectMigrationsQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "migrations"],
    queryFn: () => unwrap(api.projects[":slug"].migrations.$get({ param: { slug } })),
    refetchInterval: (q) => (q.state.data?.apps.some((a) => a.action) ? 3000 : false),
  });

export const runLogQuery = (slug: string, app: string, id: string, open: boolean) =>
  queryOptions({
    queryKey: [...base(slug, app), "log", id],
    enabled: open,
    queryFn: async () => {
      // The log is read in pages of 1000 lines until there are no more.
      const lines: { seq: number; ts: string; line: string }[] = [];
      let after = -1;
      let finished = false;
      for (let i = 0; i < 50; i++) {
        const r = await unwrap(
          api.projects[":slug"].apps[":app"].releases[":id"].log.$get({
            param: { slug, app, id },
            query: { after: String(after) },
          }),
        );
        for (const l of r.lines) lines.push({ seq: l.seq, ts: String(l.ts), line: l.line });
        finished = r.finished;
        const last = r.lines[r.lines.length - 1];
        if (!r.more || !last) break;
        after = last.seq;
      }
      return { lines, finished };
    },
    refetchInterval: (q) => (q.state.data && !q.state.data.finished ? 2000 : false),
  });

// ---- applied migrations ----------------------------------------------------------------------

export type AppliedAnswer = Awaited<ReturnType<typeof readApplied>>;

const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));

/**
 * Asks the agent what a database has applied. The first call waits on the server for a while;
 * a 202 means "not yet", so this polls the request until it is answered or fails. Errors are
 * ApiFailure with the API's fixed code (409 database_required carries `databases`).
 */
export async function readApplied(slug: string, app: string, database?: string) {
  const first = await unwrap(
    api.projects[":slug"].apps[":app"].migrations.applied.$get({
      param: { slug, app },
      query: database ? { database } : {},
    }),
  );
  let cur: Record<string, unknown> = first as Record<string, unknown>;
  for (let i = 0; i < 40 && !("applied" in cur); i++) {
    const id = typeof cur.id === "string" ? cur.id : null;
    if (!id) throw new ApiFailure(500, "internal");
    await sleep(1500);
    cur = (await unwrap(
      api.projects[":slug"].apps[":app"].migrations.applied.requests[":id"].$get({
        param: { slug, app, id },
      }),
    )) as Record<string, unknown>;
  }
  if (!("applied" in cur)) throw new ApiFailure(504, "internal");
  return cur as unknown as Extract<typeof first, { applied: unknown }>;
}

/** The databases a 409 database_required lists, for the picker. */
export function databasesOf(err: unknown): string[] {
  if (!(err instanceof ApiFailure) || err.code !== "database_required") return [];
  const d = err.body.databases;
  return Array.isArray(d) ? d.filter((x): x is string => typeof x === "string") : [];
}

export const TOOL_LABEL: Record<string, string> = {
  prisma: "Prisma",
  drizzle: "Drizzle",
  knex: "Knex",
  goose: "goose",
  django: "Django",
  rails: "Rails",
  sequelize: "Sequelize",
  typeorm: "TypeORM",
  alembic: "Alembic",
};
export const toolLabel = (t: string) => TOOL_LABEL[t] ?? t;
