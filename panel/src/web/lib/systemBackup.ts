import { queryOptions } from "@tanstack/react-query";
import { api, unwrap } from "./api";

// What the system backup API returns, from the server's own types.
export type SystemBackup = Awaited<ReturnType<typeof load>>;
const load = () => unwrap(api.admin["system-backup"].$get());

export const systemBackupQuery = () =>
  queryOptions({
    queryKey: ["admin", "system-backup"],
    queryFn: load,
    // A test or a run is going: watch it.
    refetchInterval: (q) => {
      const d = q.state.data;
      return d && "testing" in d && (d.testing || d.running) ? 2000 : false;
    },
  });

export type SystemBackupSaveBody = {
  endpoint: string;
  bucket: string;
  prefix?: string;
  enabled: boolean;
  ageRecipientDb: string;
  ageRecipientKeys: string;
  credentials?: { sealed: string; keyId: string };
};

export const systemBackupApi = {
  put: (json: SystemBackupSaveBody) => unwrap(api.admin["system-backup"].$put({ json })),
  test: () => unwrap(api.admin["system-backup"].test.$post()),
  run: () => unwrap(api.admin["system-backup"].run.$post()),
};

const OBJECT_NAMES = { db: "Database", keys: "Keys", routes: "Routes" } as const;
export const objectName = (kind: "db" | "keys" | "routes") => OBJECT_NAMES[kind];

// Plain words for the codes the agent records on a failed object.
const RUN_ERRORS: Record<string, string> = {
  dump_failed: "The data could not be read (the database dump or a file).",
  upload_failed: "The upload to the bucket failed.",
  too_large: "The backup was larger than the limit.",
  timeout: "It took too long.",
  busy: "Another backup was running; try again.",
  interrupted: "It was interrupted (the agent restarted).",
  not_configured: "The settings are incomplete.",
  recipient_invalid: "A saved age public key is not valid.",
  credentials_unreadable: "The saved credentials can't be opened. Enter them again.",
  internal: "Something went wrong on the server.",
};
export const runErrorText = (code: string | null) =>
  (code && RUN_ERRORS[code]) || "The backup failed.";

// What the page says about the two private keys, naming both.
export function systemLostKeyWarning(fpDb: string, fpKeys: string, same: boolean): string {
  if (same) {
    return `Both objects use one key (fingerprint ${fpDb}). If you lose its private key, every system backup is lost for good, and one stolen copy opens everything.`;
  }
  return `There are two private keys. The database key (fingerprint ${fpDb}) opens the database dump and the route files. The keys key (fingerprint ${fpKeys}) opens the key bundle: the agent's sealing key and its secret files. modulo keeps neither. Lose the database key and the database is gone; lose the keys key and every sealed env var and database credential in a restored database can never be read. Keep both somewhere safe, apart from the server and apart from each other.`;
}
