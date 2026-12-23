import { queryOptions } from "@tanstack/react-query";
import { api, unwrap } from "./api";
import { ApiFailure } from "./errors";

// The SQL dump download. The token comes back once, from the POST, and lives
// only in the component's state: a reload loses it and the user makes a new dump.

export type DumpStatus =
  | "queued"
  | "running"
  | "ready"
  | "downloading"
  | "done"
  | "failed"
  | "expired";

export const dumpApi = {
  request: (slug: string, db: string) =>
    unwrap(api.projects[":slug"].databases[":db"].dumps.$post({ param: { slug, db } })),
  status: (slug: string, db: string, id: string) =>
    unwrap(api.projects[":slug"].databases[":db"].dumps[":id"].$get({ param: { slug, db, id } })),
};

// A plain navigation: the browser streams the file to disk itself (no fetch, so
// nothing is held in the page and the CSP is untouched).
export function dumpFileUrl(slug: string, db: string, id: string, token: string): string {
  return `/api/projects/${encodeURIComponent(slug)}/databases/${encodeURIComponent(db)}/dumps/${encodeURIComponent(id)}/file?t=${encodeURIComponent(token)}`;
}

export const TERMINAL: ReadonlySet<DumpStatus> = new Set(["done", "failed", "expired"]);

export const dumpQuery = (slug: string, db: string, id: string | null) =>
  queryOptions({
    queryKey: ["project", slug, "database", db, "dump", id],
    queryFn: () => dumpApi.status(slug, db, id ?? ""),
    enabled: id !== null,
    refetchInterval: (q) => {
      const s = q.state.data?.status as DumpStatus | undefined;
      return s && TERMINAL.has(s) ? false : 2000;
    },
    gcTime: 0,
  });

// What a failed or expired dump means to a person. Fixed codes in, fixed text out.
const FAILURES: Record<string, string> = {
  too_large:
    "This database is too big for a download dump (the limit is 256 MB of compressed SQL). Use project backups instead: an encrypted copy in your own bucket, up to 20 GB.",
  rls_forced:
    "A table uses FORCE ROW LEVEL SECURITY, which stops the owner login from reading its own rows, so the dump was refused. Run ALTER TABLE ... NO FORCE ROW LEVEL SECURITY on it, or use project backups.",
  db_unavailable: "The dump couldn't reach the database. Check that it is running, then try again.",
  timeout:
    "The dump took too long and was stopped. Try again, or use project backups for a database this big.",
  panel_restarted:
    "The panel restarted while the dump waited, so the file can no longer be read. Make a new dump.",
  interrupted: "The dump was interrupted. Make a new dump.",
  forbidden: "You no longer have the role to download a dump of this database.",
  not_configured: "Dumps aren't set up on this server yet.",
};

export function dumpFailure(code: string | null, status: DumpStatus): string {
  if (code && FAILURES[code]) return FAILURES[code];
  if (status === "expired") return "The link expired. Make a new dump.";
  return "The dump failed. Try again in a moment.";
}

// Messages for the request itself (the POST).
export function dumpRequestError(err: unknown): string | null {
  if (!(err instanceof ApiFailure)) return null;
  if (err.code === "busy") {
    return "A dump of this database is already running or waiting to be downloaded. Finish or wait for it, then try again.";
  }
  if (err.code === "not_supported") return "Only Postgres databases have a SQL dump.";
  if (err.code === "db_unreachable") return "The database isn't running right now.";
  return null;
}

export function fmtDumpBytes(n: number): string {
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  return `${Math.max(1, Math.round(n / 1024))} KB`;
}
