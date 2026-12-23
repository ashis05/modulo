// What the API's `{ error }` codes mean to a person. Unknown codes fall back
// to a generic line, never to the raw code.
const MESSAGES: Record<string, string> = {
  unauthenticated: "Your session has ended. Sign in again.",
  refused: "Your access to modulo was removed.",
  forbidden: "You don't have the role for that.",
  not_found: "That doesn't exist, or you don't have access to it.",
  invalid_input: "Some of that input isn't valid.",
  invalid_slug: "That slug isn't valid. Use lowercase letters, digits and single hyphens.",
  slug_taken: "That slug is already taken on modulo. Pick another.",
  repo_not_available:
    "You can't connect that repository. Check that the GitHub App is installed on it and that you can see it.",
  reauth_required: "GitHub needs you to sign in again. Sign out, then sign back in with GitHub.",
  github_unavailable: "GitHub didn't answer. Try again in a moment.",
  branch_not_found: "That branch was not found, or your GitHub account cannot see this repository.",
  invalid_branch: "That is not a valid branch name.",
  rate_limited: "You're going too fast. Wait a minute, then try again.",
  too_many_streams: "Too many logs are open right now. Try again in a moment.",
  slug_mismatch: "The slug you typed doesn't match.",
  rule_exists: "That rule already exists.",
  last_admin: "modulo needs at least one platform admin. Make someone else an admin first.",
  member_not_found: "That person is no longer a member.",
  invite_not_found: "That invite is no longer pending.",
  already_member: "They're already a member of this project.",
  already_invited: "They already have a pending invite.",
  owner_required: "Only an owner can grant, change or remove the owner role.",
  cannot_raise_own_role: "You can't raise your own role.",
  last_owner: "A project needs at least one owner.",
  agent_key_missing:
    "The agent hasn't published its key yet, so values can't be saved. Try again shortly.",
  too_large: "That's too much to save at once. Send fewer or smaller values.",
  nothing_to_redeploy: "Nothing to redeploy: push a commit first.",
  image_pruned: "This image was removed to save space. Rebuild this commit.",
  prune_running: "A cleanup is already queued or running.",
  prune_too_soon: "A cleanup was queued a moment ago. Give it a couple of minutes.",
  not_running: "That build has already finished, so there is nothing to stop.",
  never_live: "That deployment never went live, so it can't be promoted.",
  app_deleting: "This app is being deleted.",
  confirmation_mismatch: "The name you typed doesn't match the app.",
  not_verified: "Only a verified domain can be the primary one. Wait until it is active.",
  wildcard_not_allowed: "A wildcard name can't be the primary domain. Pick a single hostname.",
  not_primary: "That domain is not the primary one.",
  name_in_use: "That name is already in use in this project. Pick another.",
  limit_reached:
    "modulo's limit of 50 custom hostnames is reached. Remove one you don't need first.",
  cloudflare_not_configured:
    "Custom domains are turned off: modulo has no Cloudflare token configured yet.",
  mode_unavailable: "Connected Cloudflare accounts aren't available yet.",
  account_required: "Pick the connected Cloudflare account that manages this domain.",
  account_not_connected: "That Cloudflare account isn't connected right now. Check its status.",
  no_zone:
    "That name isn't inside a zone the connected Cloudflare account can see. Add the zone to the token, or pick another account.",
  account_in_use: "That Cloudflare account is already connected to modulo.",
  account_disconnecting: "That Cloudflare account is being disconnected.",
  not_checkable: "This domain isn't waiting for DNS, so there is nothing to check.",
  // databases (lifecycle)
  project_limit: "This project already has the most databases it can have (4).",
  platform_limit: "The server already runs the most databases it can (12).",
  disk_budget: "The server has no disk budget left for another database.",
  memory_budget: "The server has no memory budget left for another database.",
  already_linked: "That app is already linked to this database.",
  env_key_in_use: "That variable name is already used by an env var or another link of this app.",
  invalid_version: "That version isn't offered. Pick one from the list.",
  duplicate_app: "The same app is listed twice. Pick each app once.",
  not_in_error: "Retry only works on a database that failed to start.",
  not_restartable: "This database can't be restarted right now.",
  not_renamable: "This database can't be moved to the new name right now.",
  rename_in_progress: "This database is already being moved to the new name.",
  not_ready: "The database isn't ready yet. Wait until it is running.",
  rotation_in_progress: "A password change is already running for this database.",
  deleting: "This database is being deleted.",
  skip_mismatch: 'To delete without a backup, type "no backup" exactly.',
  env_limit:
    "That would pass the limit of 200 variables and 48 KB of values for this project or app. Remove some variables or shorten values, then try again.",
  set_by_database: "That variable is set by a linked database. Change it on the Databases page.",
  has_apps_or_databases: "Delete this project's apps and databases first.",
  // database browser (400 to 503, and the 422 codes of a request that ended)
  bad_request: "That request isn't valid. Check it and try again.",
  bad_value: "A value doesn't fit its column. Check it and try again.",
  db_unreachable: "modulo can't reach the database. It may be starting or restarting.",
  needs_confirm: "That change needs a confirmation first.",
  busy: "The database is busy with another request. Try again in a moment.",
  too_many: "You already have 3 requests running. Wait for one to finish, or cancel it.",
  not_configured: "The database browser isn't set up on this server yet.",
  not_implemented: "That isn't available on this server yet.",
  timeout: "The database took too long to answer. Narrow the filters, or try again.",
  read_only_guard: "Writes are blocked because this database is over 120% of its quota.",
  interrupted:
    "The request was interrupted. If it was a change, it may have been applied: check before running it again.",
  failed: "The request failed. Try again.",
  // backups
  invalid_endpoint:
    "That isn't a usable endpoint. Use the https address of your bucket's S3 API, like https://<account-id>.r2.cloudflarestorage.com, with no path.",
  invalid_bucket:
    "That isn't a valid bucket name. Use 3 to 63 lowercase letters, digits, dots and hyphens.",
  invalid_prefix:
    "That folder prefix isn't valid. Use letters, digits, dots, hyphens and slashes, with no '..'.",
  invalid_recipient:
    "That isn't a valid age public key. It starts with age1 and is 62 characters long.",
  invalid_credentials:
    "The saved credentials were not sealed correctly. Reload the page and save again.",
  credentials_required:
    "Enter the access key id and secret key again: they are needed when the endpoint changes.",
  key_changed: "The server's key changed while you were working. Save again to retry.",
  no_target: "This project has no backup bucket connected yet.",
  untested:
    "Test the connection first: a backup only runs after a passed test of the saved settings.",
  target_disabled: "Backups are paused for this project. Turn them on in the backup settings.",
  target_untested: "The connection test hasn't passed yet. Run it from the project's Backups page.",
  redis_not_included: "This project's backups don't include Redis databases.",
  backup_running: "A backup of this database is already waiting or running.",
  same_not_available:
    "Restoring over the live database isn't available yet. Restore into a new database instead.",
  invalid_key: "The key wasn't sealed correctly. Reload the page and try again.",
  not_restorable: "That backup can't be restored: it didn't finish, or it was removed.",
  redis_not_supported: "Redis backups can't be restored from here yet.",
  restore_running: "Another restore is running in this project. Wait for it to finish.",
  database_limit:
    "This project already has the most databases it can have (4). Delete one first: the restore needs room for a new database.",
  cancelled: "The request was cancelled.",
  // approvals and modulo.yml
  not_pending: "That request was already decided, or a newer one replaced it.",
  request_stale:
    "Something newer went live since this was asked for, so the request was closed. Nothing was changed.",
  plan_changed: "The plan changed while you were looking. Read it again, then approve.",
  plan_has_problems: "The plan has problems, so it can't be approved.",
  removals_incomplete: "Choose what happens to each removed app.",
  repo_already_connected: "That repository is already connected to a project.",
  too_many_sources: "This project already has the most connected repositories it can have (10).",
  managed_by_file: "That setting is managed by modulo.yml. Change it in the file.",
  // migrations and rollbacks
  wrong_name: "The name you typed doesn't match the app.",
  no_rollback_command: "This app has no rollback command. Set one in the app's settings first.",
  not_live: "Nothing from this app is live right now, so there is nothing to undo.",
  deploy_in_progress: "A build or deploy of this app is running. Wait for it to finish.",
  action_in_progress: "Another undo or restore of this app is already waiting or running.",
  snapshot_gone: "That snapshot is gone or not ready, so it can't be restored.",
  database_not_linked: "That snapshot is of a database that is no longer linked to this app.",
  request_pending: "A restore for this app is already waiting for an admin.",
  too_many_pending_requests: "There are too many requests waiting. Wait for an admin to answer.",
  no_database: "This app has no Postgres database linked.",
  database_required: "This app has more than one database. Pick which one.",
  internal: "Something went wrong on the server. Try again.",
};

const REFUSAL_REASONS: Record<string, string> = {
  not_allowlisted: "that GitHub account isn't on the allowlist",
  blocked: "that GitHub account is blocked",
};

export class ApiFailure extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly body: Record<string, unknown> = {},
  ) {
    super(code);
  }

  get needs(): string | undefined {
    return typeof this.body.needs === "string" ? this.body.needs : undefined;
  }

  get reason(): string | undefined {
    return typeof this.body.reason === "string" ? this.body.reason : undefined;
  }

  // Field-level messages from a 400 invalid_input.
  get issues(): { path: string; message: string }[] {
    const raw = this.body.issues;
    return Array.isArray(raw) ? (raw as { path: string; message: string }[]) : [];
  }
}

export function errorMessage(err: unknown): string {
  if (err instanceof ApiFailure) {
    if (err.code === "forbidden" && err.needs) return `That needs the ${err.needs} role.`;
    if (err.code === "invalid_input" && err.issues[0]) return err.issues[0].message;
    if (err.code === "invalid_hostname" && typeof err.body.message === "string") {
      return err.body.message;
    }
    if (err.code === "invitee_refused") {
      const why = (err.reason && REFUSAL_REASONS[err.reason]) || "the gate would refuse them";
      return `Can't invite them: ${why}. Ask a platform admin.`;
    }
    if (err.code === "managed_by_file") {
      const f = err.body.fields;
      const names = Array.isArray(f) ? f.filter((x): x is string => typeof x === "string") : [];
      return names.length
        ? `${names.slice(0, 6).join(", ")} ${names.length === 1 ? "is" : "are"} managed by modulo.yml. Change ${names.length === 1 ? "it" : "them"} in the file.`
        : "That setting is managed by modulo.yml. Change it in the file.";
    }
    if (/^sqlstate:[0-9A-Z]{5}$/.test(err.code)) {
      return "The database refused that statement. Check it and try again.";
    }
    return MESSAGES[err.code] ?? "Something went wrong. Try again.";
  }
  if (err instanceof TypeError) return "Can't reach the server. Check your connection.";
  return "Something went wrong. Try again.";
}
