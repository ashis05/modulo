import { queryOptions } from "@tanstack/react-query";
import { api, unwrap } from "./api";
import { sealToAgent } from "./dbcredential";
import { dbAccessApi } from "./queries";

// What the backup settings API returns, from the server's own types.
export type BackupTarget = Awaited<ReturnType<typeof loadTarget>>;
const loadTarget = (slug: string) =>
  unwrap(api.projects[":slug"]["backup-target"].$get({ param: { slug } }));

export const backupTargetQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "backup-target"],
    queryFn: () => loadTarget(slug),
    // A connection test is running: watch it.
    refetchInterval: (q) => {
      const d = q.state.data;
      return d && "testing" in d && d.testing ? 2000 : false;
    },
  });

export type BackupSaveBody = {
  endpoint: string;
  bucket: string;
  prefix?: string;
  includeRedis: boolean;
  enabled: boolean;
  ageRecipient: string;
  credentials?: { sealed: string; keyId: string };
};

export const backupApi = {
  put: (slug: string, json: BackupSaveBody) =>
    unwrap(api.projects[":slug"]["backup-target"].$put({ param: { slug }, json })),
  remove: (slug: string, confirm: string) =>
    unwrap(api.projects[":slug"]["backup-target"].$delete({ param: { slug }, json: { confirm } })),
  test: (slug: string) =>
    unwrap(api.projects[":slug"]["backup-target"].test.$post({ param: { slug } })),
};

// The credentials are sealed HERE to the agent's public key, so the panel only
// ever stores a sealed box it cannot open. The plaintext lives in this
// function's scope for the length of one call.
export async function sealCredentials(
  accessKeyId: string,
  secretAccessKey: string,
): Promise<{ sealed: string; keyId: string }> {
  const key = await dbAccessApi.agentKey();
  const json = JSON.stringify({ access_key_id: accessKeyId, secret_access_key: secretAccessKey });
  return { sealed: await sealToAgent(json, key.publicKey), keyId: key.keyId };
}

// The fixed codes the agent records for a connection test (contracts BackupErr*),
// in plain words and with the thing to do about each.
const TEST_ERRORS: Record<string, string> = {
  not_configured: "The saved settings are incomplete. Save them again.",
  auth_failed:
    "The bucket refused the access key. Check the key and secret, and that the token can read and write this bucket.",
  bucket_missing:
    "That bucket doesn't exist at this endpoint. Check the bucket name and the endpoint.",
  endpoint_unreachable:
    "modulo couldn't reach the endpoint. Check the address, and that it is a public https address.",
  upload_failed: "The test file could not be written and read back. Check the token's permissions.",
  timeout: "The bucket took too long to answer. Try again.",
  interrupted: "The test was interrupted. Try again.",
  recipient_invalid: "The saved age public key is not valid. Replace the key.",
  credentials_unreadable:
    "modulo can't open the saved credentials (the server's key changed). Enter the access key and secret again.",
  internal:
    "Something went wrong on the server. Try again, and tell an admin if it keeps happening.",
};

export function testErrorText(code: string | null | undefined): string {
  return (code && TEST_ERRORS[code]) || "The connection test failed. Try again.";
}

// Why a database delete stopped (databases.delete_blocked_code: the final
// backup's fixed code), with the thing to do about it.
export const SKIP_WORD = "no backup";

const BLOCKED: Record<string, string> = {
  db_unavailable: "the database is not running, so it cannot be dumped",
  target_untested: "the backup settings have not passed a connection test",
  not_configured: "the backup settings are missing or turned off",
  auth_failed: "the bucket refused the access key",
  bucket_missing: "the bucket does not exist",
  endpoint_unreachable: "the bucket could not be reached",
  upload_failed: "the backup could not be written to the bucket",
  dump_failed: "the dump failed",
  rls_forced: "a table forces row level security, which the dump cannot read",
  too_large: "the backup is larger than the size limit",
  timeout: "the backup took too long",
  busy: "another backup kept the server busy for too long",
  interrupted: "the backup was interrupted",
  credentials_unreadable: "the saved bucket credentials cannot be opened",
  recipient_invalid: "the saved age public key is not valid",
  forbidden: "you may not take backups here",
  empty: "the database has no data to back up",
};

export function deleteBlockedText(code: string | null | undefined): string {
  const why = (code && BLOCKED[code]) || "the backup failed";
  return `Delete stopped: the final backup failed (${why}). Fix the backup settings and try again, or delete without a backup (type "${SKIP_WORD}").`;
}

// ---- the list and restore ---------------------------------------------------------

const loadDbBackups = (slug: string, db: string) =>
  unwrap(api.projects[":slug"].databases[":db"].backups.$get({ param: { slug, db } }));
export type DbBackups = Awaited<ReturnType<typeof loadDbBackups>>;
export type BackupItem = DbBackups["backups"][number];

const isOpen = (b: { status: string }) => b.status === "queued" || b.status === "running";

export const dbBackupsQuery = (slug: string, db: string) =>
  queryOptions({
    queryKey: ["project", slug, "databases", db, "backups"],
    queryFn: () => loadDbBackups(slug, db),
    // A backup is running: watch it.
    refetchInterval: (q) => (q.state.data?.backups.some(isOpen) ? 3000 : false),
  });

const loadProjectBackups = (slug: string) =>
  unwrap(api.projects[":slug"].backups.$get({ param: { slug } }));
export type ProjectBackups = Awaited<ReturnType<typeof loadProjectBackups>>;

export const projectBackupsQuery = (slug: string) =>
  queryOptions({
    queryKey: ["project", slug, "backups"],
    queryFn: () => loadProjectBackups(slug),
    refetchInterval: (q) => (q.state.data?.backups.some(isOpen) ? 3000 : false),
  });

const loadRestore = (slug: string, id: string) =>
  unwrap(api.projects[":slug"].restores[":id"].$get({ param: { slug, id } }));
export type RestoreProgress = Awaited<ReturnType<typeof loadRestore>>;

export const restoreQuery = (slug: string, id: string) =>
  queryOptions({
    queryKey: ["project", slug, "restores", id],
    queryFn: () => loadRestore(slug, id),
    // Poll until it ends.
    refetchInterval: (q) =>
      q.state.data && ["done", "failed"].includes(q.state.data.status) ? false : 1500,
  });

export const RESTORE_WORD = "restore";

export const backupRunApi = {
  now: (slug: string, db: string) =>
    unwrap(api.projects[":slug"].databases[":db"].backups.$post({ param: { slug, db } })),
};

// The private key is sealed HERE, in the browser, to the agent's public key. The
// plaintext exists in this call's scope only; the caller clears its own copy.
export async function sealRestoreKey(
  privateKey: string,
): Promise<{ sealed: string; keyId: string }> {
  const key = await dbAccessApi.agentKey();
  const json = JSON.stringify({ private_key: privateKey.trim() });
  return { sealed: await sealToAgent(json, key.publicKey), keyId: key.keyId };
}

export async function startRestore(slug: string, backupId: string, privateKey: string) {
  const key = await sealRestoreKey(privateKey);
  return unwrap(
    api.projects[":slug"].backups.restore.$post({
      param: { slug },
      json: { backupId, target: "scratch", confirm: RESTORE_WORD, key },
    }),
  );
}

// A backup's last error, as the fixed code the agent recorded, in plain words.
const BACKUP_ERRORS: Record<string, string> = {
  not_configured: "The backup settings were removed or are incomplete.",
  target_untested: "The connection test has not passed, so the backup did not start.",
  auth_failed: "The bucket refused the access key.",
  bucket_missing: "The bucket does not exist at this endpoint.",
  endpoint_unreachable: "modulo could not reach the bucket.",
  upload_failed: "The upload to the bucket failed.",
  dump_failed: "The database could not be dumped.",
  db_unavailable: "The database was not reachable or refused its login.",
  timeout: "The backup took too long and was stopped.",
  too_large: "The backup is bigger than the size limit.",
  busy: "Another backup was running for too long. It will be tried again.",
  interrupted: "The agent restarted during the backup.",
  rls_forced:
    "A table uses FORCE ROW LEVEL SECURITY, which pg_dump refuses. Turn that off for the backup, or ask an admin.",
  empty: "The Redis database has no keys, so there was nothing to back up.",
  credentials_unreadable: "modulo can't open the saved bucket credentials. Enter them again.",
  recipient_invalid: "The saved age public key is not valid.",
  prune_failed: "An old backup could not be removed from the bucket. It will be tried again.",
  forbidden: "The person who asked is no longer allowed to.",
  internal: "Something went wrong on the server.",
};

export function backupErrorText(code: string | null | undefined): string {
  return (code && BACKUP_ERRORS[code]) || "The backup failed.";
}

// A restore's failure, as the fixed code, with what to do about it.
const RESTORE_ERRORS: Record<string, string> = {
  key_invalid: "That isn't a private key age can read. Nothing was changed.",
  key_mismatch:
    "That key can't open this backup. It is not the key the backup was encrypted to (check the fingerprint). Nothing was changed.",
  key_expired: "The key was not used in time and was discarded. Start the restore again.",
  corrupt:
    "The backup file in the bucket is damaged, was changed, or is not the file modulo uploaded. Nothing was changed.",
  object_missing: "The backup file is no longer in the bucket.",
  unsupported: "This kind of backup can't be restored here yet.",
  limit_reached: "There is no room for another database in this project or on the server.",
  scratch_failed: "The new database did not start.",
  restore_failed:
    "The database refused the backup's SQL. The restore ran in one transaction, so nothing was applied.",
  busy: "Another backup or restore was running for too long. Try again.",
  timeout: "The restore took too long and was stopped.",
  interrupted:
    "The agent restarted during the restore. The key lives only in the agent's memory, so it could not try again. Start the restore again.",
  not_configured: "The backup settings were removed, so the bucket can't be reached.",
  auth_failed: "The bucket refused the access key.",
  bucket_missing: "The bucket does not exist at this endpoint.",
  endpoint_unreachable: "modulo could not reach the bucket.",
  credentials_unreadable: "modulo can't open the saved bucket credentials. Enter them again.",
  forbidden: "You are no longer allowed to restore backups in this project.",
  internal: "Something went wrong on the server.",
};

export function restoreErrorText(code: string | null | undefined): string {
  return (code && RESTORE_ERRORS[code]) || "The restore failed. Nothing was changed.";
}

export function formatBytes(n: number | null | undefined): string {
  if (n == null) return "-";
  if (n < 1024) return `${n} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 ? 1 : 0)} ${units[i]}`;
}

// The commands that open a backup on a laptop with no Modulo involved (docs/RECOVERY.md).
export function laptopCommands(fileName = "backup.sql.gz.age"): string {
  return [
    "# 1. Download the file from your bucket (any S3 tool works), for example:",
    `#    aws s3 cp --endpoint-url https://<account-id>.r2.cloudflarestorage.com s3://<bucket>/<key> ${fileName}`,
    "# 2. Decrypt, unzip and load it into an empty Postgres database:",
    `age -d -i key.txt ${fileName} | gunzip | psql "postgres://<user>:<password>@<host>:5432/<database>"`,
  ].join("\n");
}
