import { ApiFailure } from "./errors";
import { ACTION_ERRORS } from "./releases";

// Pure helpers for change requests: how a plan reads in plain words, which
// removal choices are complete, and what an approve answer means. No React here, so tests
// can cover every plan item type and the approve flow directly.
//
// Everything below handles untrusted text (commit messages, GitHub logins, file problems,
// plan messages). It is only ever rendered as text, and `clip` keeps it short.

export type PlanFieldChange = { field: string; from: string; to: string };

export type PlanItem = {
  type: string;
  app?: string;
  database?: string;
  crate?: string;
  quotaMb?: number;
  fields?: PlanFieldChange[];
  message?: string;
};

export type ItemGroup = "problem" | "change" | "deploy" | "note";

export const PLAN_GROUPS: { id: ItemGroup; title: string }[] = [
  { id: "problem", title: "Problems" },
  { id: "change", title: "Changes" },
  { id: "deploy", title: "Deployments" },
  { id: "note", title: "Notes" },
];

export function groupOf(type: string): ItemGroup {
  if (type === "problem") return "problem";
  if (type === "note") return "note";
  if (type === "app_deploy") return "deploy";
  return "change";
}

/** Text from outside (commits, logins, file problems) cut to a length that fits a page. */
export function clip(text: string | null | undefined, max = 200): string {
  const t = (text ?? "").replace(/\s+/g, " ").trim();
  return t.length > max ? `${t.slice(0, max - 1)}…` : t;
}

/** The first line of a commit message, clipped. */
export const commitTitle = (msg: string | null | undefined, max = 120) =>
  clip((msg ?? "").split("\n")[0], max);

export const FIELD_LABEL: Record<string, string> = {
  root: "Root directory",
  port: "Port",
  health: "Health check path",
  health_timeout: "Start timeout (seconds)",
  memory: "Memory (MB)",
  cpu: "CPU (millicores)",
  read_only: "Read-only filesystem",
  databases: "Linked databases",
  crates: "Linked crates",
  release: "Release command",
  release_timeout: "Release timeout (seconds)",
  rollback: "Rollback command",
};
export const fieldLabel = (f: string) => FIELD_LABEL[f] ?? clip(f, 40);

/** A value as text: empty reads as "not set". */
export const valueText = (v: string | null | undefined) => (v ? clip(v, 80) : "not set");

export type ItemView = {
  group: ItemGroup;
  /** One plain sentence. */
  title: string;
  /** Field lines, with old and new values where the item has them. */
  fields: { label: string; from: string | null; to: string }[];
  /** Extra text: a problem, a note, or what the change keeps. */
  detail?: string;
};

export function describeItem(item: PlanItem): ItemView {
  const app = clip(item.app, 60);
  const db = clip(item.database, 60);
  const crate = clip(item.crate, 60);
  const fields = (item.fields ?? []).map((f) => ({
    label: fieldLabel(f.field),
    from: item.type === "app_update" ? valueText(f.from) : null,
    to: valueText(f.to),
  }));
  const base = { group: groupOf(item.type), fields } as const;
  switch (item.type) {
    case "app_create":
      return { ...base, title: `Create the app ${app}`, detail: "It is built after this applies." };
    case "app_adopt":
      return {
        ...base,
        title: `Let the file manage the existing app ${app}`,
        detail: "The settings the file writes become read-only in the panel.",
      };
    case "app_update":
      return { ...base, title: `Change the app ${app}` };
    case "field_release":
      return {
        ...base,
        fields: fields.map((f) => ({ ...f, from: null })),
        title: `Stop managing settings of ${app}`,
        detail: "The app keeps its values. You can edit them in the panel again.",
      };
    case "app_remove":
      return {
        ...base,
        title: `${app} is no longer in the file`,
        detail: "Delete the app, or keep it and manage it in the panel.",
      };
    case "database_create":
      return { ...base, title: `Create the database ${db}` };
    case "database_link":
      return { ...base, title: `Link the database ${db} to ${app}` };
    case "link_release":
      return {
        ...base,
        title: `Stop managing the link from ${app} to ${db}`,
        detail: "The link stays. You can change it in the panel again.",
      };
    case "crate_create":
      return {
        ...base,
        title: `Create the crate ${crate}`,
        detail: item.quotaMb ? `Quota ${item.quotaMb} MB. It has no backup.` : "It has no backup.",
      };
    case "crate_link":
      return {
        ...base,
        title: `Link the crate ${crate} to ${app}`,
        detail: item.message ? `Variable prefix ${clip(item.message, 40)}` : undefined,
      };
    case "crate_link_release":
      return {
        ...base,
        title: `Stop managing the link from ${app} to the crate ${crate}`,
        detail: "The link stays. You can change it in the panel again.",
      };
    case "app_deploy":
      return { ...base, title: `Build and deploy ${app}` };
    case "problem":
      return { ...base, title: "Problem", detail: clip(item.message, 400) };
    case "note":
      return { ...base, title: "Note", detail: clip(item.message, 400) };
    default:
      // A type this panel doesn't know: show it as text, and let it block nothing it can't read.
      return { ...base, title: clip(item.type, 40) || "Unknown item", detail: clip(item.message) };
  }
}

export const hasProblems = (plan: readonly PlanItem[]) => plan.some((i) => i.type === "problem");

export const removedApps = (plan: readonly PlanItem[]): string[] =>
  plan.filter((i) => i.type === "app_remove" && i.app).map((i) => i.app as string);

// ---- removals -------------------------------------------------------------------------------

/** What the approver chose for one removed app. `typed` is what they typed to confirm a delete. */
export type RemovalChoice = { action: "delete"; typed: string } | { action: "keep" };
export type RemovalChoices = Record<string, RemovalChoice | undefined>;

export const removalDone = (app: string, c: RemovalChoice | undefined): boolean =>
  !!c && (c.action === "keep" || c.typed === app);

/** Every `app_remove` has a choice, and each delete has its name typed exactly. */
export const removalsComplete = (plan: readonly PlanItem[], choices: RemovalChoices): boolean =>
  removedApps(plan).every((app) => removalDone(app, choices[app]));

/** The `removals` field of the approve call. Only apps in the plan are sent. */
export function removalsBody(
  plan: readonly PlanItem[],
  choices: RemovalChoices,
): Record<string, { action: "delete"; confirm: string } | { action: "keep" }> | undefined {
  const apps = removedApps(plan);
  if (apps.length === 0) return undefined;
  const out: Record<string, { action: "delete"; confirm: string } | { action: "keep" }> = {};
  for (const app of apps) {
    const c = choices[app];
    if (c?.action === "delete") out[app] = { action: "delete", confirm: c.typed };
    else out[app] = { action: "keep" };
  }
  return out;
}

// ---- who can do what ------------------------------------------------------------------------

export type Decision = { ok: true } | { ok: false; why: string };

/** Whether the approve button may be pressed. The API refuses the same cases. */
export function canApprove(args: {
  allowed: boolean;
  status: string;
  plan: readonly PlanItem[];
  choices: RemovalChoices;
  /** An undo or restore: the app's name, which must be typed. Omit for other kinds. */
  needsName?: string | null;
  typedName?: string;
}): Decision {
  if (!args.allowed) return { ok: false, why: "Only a project admin can approve." };
  if (args.status !== "pending") return { ok: false, why: "This request is no longer waiting." };
  if (hasProblems(args.plan)) return { ok: false, why: "Fix the problems in the file first." };
  if (!removalsComplete(args.plan, args.choices)) {
    return { ok: false, why: "Choose what happens to each removed app." };
  }
  if (args.needsName && args.typedName !== args.needsName) {
    return { ok: false, why: `Type ${clip(args.needsName, 60)} to approve.` };
  }
  return { ok: true };
}

// ---- the approve answer ---------------------------------------------------------------------

export type ApproveOutcome =
  /** The plan or the status moved on: reload the request, say so, never approve again by itself. */
  { kind: "reload"; message: string } | { kind: "error"; message: string };

export function approveOutcome(err: unknown): ApproveOutcome {
  if (err instanceof ApiFailure) {
    switch (err.code) {
      case "plan_changed":
        return {
          kind: "reload",
          message: "The plan changed while you were looking. Read it again, then approve.",
        };
      case "not_pending":
        return {
          kind: "reload",
          message: "This request was already decided, or a newer one replaced it.",
        };
      case "request_stale":
        return {
          kind: "reload",
          message:
            typeof err.body.message === "string" && err.body.message
              ? clip(err.body.message, 400)
              : "Something newer went live since this was asked for, so it was closed. Nothing was changed.",
        };
      case "wrong_name":
        return { kind: "error", message: "The name you typed doesn't match the app." };
      case "app_deleting":
        return { kind: "error", message: "This app is being deleted, so it can't be approved." };
      case "no_rollback_command":
      case "not_live":
      case "deploy_in_progress":
      case "action_in_progress":
      case "snapshot_gone":
      case "database_not_linked": {
        const m = ACTION_ERRORS[err.code];
        if (m) return { kind: "error", message: `${m} Nothing was changed.` };
        break;
      }
      case "plan_has_problems":
        return { kind: "error", message: "The plan has problems, so it can't be approved." };
      case "removals_incomplete":
        return { kind: "error", message: "Choose what happens to each removed app." };
    }
  }
  return { kind: "error", message: "" };
}

// ---- statuses and kinds in words ------------------------------------------------------------

export const KIND_LABEL: Record<string, string> = {
  push: "Push",
  build: "Build",
  redeploy: "Redeploy",
  rollback: "Rollback",
};

export const STATUS_LABEL: Record<string, string> = {
  pending: "Waiting",
  applying: "Applying",
  applied: "Applied",
  rejected: "Rejected",
  superseded: "Replaced",
  failed: "Failed",
};

export const kindLabel = (k: string) => KIND_LABEL[k] ?? clip(k, 20);
export const statusLabel = (s: string) => STATUS_LABEL[s] ?? clip(s, 20);

/** The pusher in words. A GitHub login with no Modulo user is said so, plainly. */
export function whoLabel(c: { requestedByLogin?: string | null; pusherLogin?: string | null }): {
  name: string;
  unmatched: boolean;
} {
  if (c.requestedByLogin) return { name: clip(c.requestedByLogin, 60), unmatched: false };
  if (c.pusherLogin) return { name: clip(c.pusherLogin, 60), unmatched: true };
  return { name: "Unknown", unmatched: true };
}

// ---- file status ----------------------------------------------------------------------------

export const SOURCE_STATUS: Record<string, { label: string; tone: "ok" | "run" | "bad" | "mute" }> =
  {
    waiting: { label: "Waiting for the first read", tone: "run" },
    ok: { label: "OK", tone: "ok" },
    invalid: { label: "Invalid", tone: "bad" },
    missing: { label: "No modulo.yml found", tone: "mute" },
  };

export type FileProblem = { line?: number | null; message: string };

/** Problems arrive as a jsonb array. Take what looks right, drop what doesn't, and keep it short. */
export function parseProblems(raw: unknown): FileProblem[] {
  if (!Array.isArray(raw)) return [];
  const out: FileProblem[] = [];
  for (const p of raw.slice(0, 20)) {
    if (typeof p === "string") {
      // The agent writes "modulo.yml: line 3: message", or without the line.
      const m = /^(?:[^:\n]{1,60}:\s*)?line (\d+):\s*([\s\S]*)$/.exec(p);
      if (m?.[1] && m[2] !== undefined) out.push({ line: Number(m[1]), message: clip(m[2], 300) });
      else out.push({ message: clip(p.replace(/^modulo\.ya?ml:\s*/, ""), 300) });
    } else if (p && typeof p === "object") {
      const o = p as Record<string, unknown>;
      const msg =
        typeof o.message === "string" ? o.message : typeof o.msg === "string" ? o.msg : "";
      const line = typeof o.line === "number" && o.line > 0 ? o.line : null;
      if (msg) out.push({ line, message: clip(msg, 300) });
    }
  }
  return out;
}

// ---- a 202 from build, redeploy or rollback --------------------------------------------------

/** The answer of a build, redeploy or rollback call that only made a request. */
export function requestedId(body: unknown): string | null {
  if (!body || typeof body !== "object") return null;
  const o = body as Record<string, unknown>;
  return o.requested === true && typeof o.changeId === "string" ? o.changeId : null;
}

/** Buttons for people without deploy.approve say "Request ...". */
export const requestLabel = (canApprove: boolean, plain: string, request: string) =>
  canApprove ? plain : request;

// ---- titles and summaries ---------------------------------------------------------------------

export type RequestLike = {
  kind: string;
  appSlug?: string | null;
  repoFullName?: string | null;
  branch?: string | null;
};

/** One line that says what the request is. */
export function requestTitle(c: RequestLike): string {
  const app = clip(c.appSlug, 60);
  switch (c.kind) {
    case "push": {
      const repo = clip(c.repoFullName, 80) || "a repository";
      return c.branch ? `Push to ${repo}@${clip(c.branch, 60)}` : `Push to ${repo}`;
    }
    case "build":
      return `Build ${app}`;
    case "redeploy":
      return `Redeploy ${app}`;
    case "rollback":
      return `Roll back ${app}`;
    case "release_rollback":
      return `Undo the last migration of ${app}`;
    case "release_restore":
      return `Restore the database of ${app}`;
    default:
      return clip(c.kind, 40);
  }
}

/** "2 changes, 1 build" for a list row. */
export function planSummary(plan: readonly PlanItem[]): string {
  let changes = 0;
  let deploys = 0;
  let problems = 0;
  for (const i of plan) {
    const g = groupOf(i.type);
    if (g === "change") changes++;
    else if (g === "deploy") deploys++;
    else if (g === "problem") problems++;
  }
  const parts: string[] = [];
  if (changes) parts.push(`${changes} ${changes === 1 ? "change" : "changes"}`);
  if (deploys) parts.push(`${deploys} ${deploys === 1 ? "deploy" : "deploys"}`);
  if (problems) parts.push(`${problems} ${problems === 1 ? "problem" : "problems"}`);
  return parts.join(", ");
}

/** What a request that has no plan items does, in a sentence. */
export function kindSentence(kind: string): string {
  switch (kind) {
    case "build":
      return "Builds the commit named here, then deploys it. It can only be approved if nothing newer went live since it was asked for.";
    case "redeploy":
      return "Runs the image of the deployment it was asked from again, with the current environment variables. It can only be approved while that deployment is still the live one.";
    case "rollback":
      return "Runs an earlier deployment's image again, with the current environment variables. A rollback can go back to an older version on purpose, so it is always allowed.";
    case "release_rollback":
      return "Runs the app's rollback command once, in a one-off container. The app keeps running while it does, and the code that runs may expect the migration that is undone.";
    case "release_restore":
      return "Puts the database back to how it was at the snapshot. Every app linked to that database is stopped while it restores, and everything written since the snapshot is lost. A copy of the current data is saved first.";
    default:
      return "";
  }
}

/** A member's undo or restore, waiting for an admin like a build or a deploy. */
export const isReleaseKind = (kind: string) =>
  kind === "release_rollback" || kind === "release_restore";

export type DeploymentView = {
  id: string;
  commitSha: string | null;
  commitMessage: string | null;
  createdAt: string | Date;
  liveAt?: string | Date | null;
};

/** What the server compared for a waiting build, redeploy or rollback. */
export type Freshness = {
  live: DeploymentView | null;
  source: DeploymentView | null;
  outOfDate: "live_changed" | "newer_live" | "source_gone" | "expired" | null;
  olderThanLive: boolean;
};

/** Why an out of date request can't be approved, in words. */
export function outOfDateText(reason: Freshness["outOfDate"]): string {
  switch (reason) {
    case "live_changed":
      return "Something else went live after this redeploy was asked for. Approving it would put older code back. Reject it and ask again.";
    case "newer_live":
      return "A newer deployment went live after this build was asked for. Approving it would put older code back. Reject it and ask again.";
    case "expired":
      return "This request waited more than 24 hours, so it can't be approved any more. Reject it and ask again.";
    case "source_gone":
      return "The deployment this request was made from no longer exists. Reject it.";
    default:
      return "";
  }
}

export const isWaiting = (status: string) => status === "pending";

// ---- fields owned by modulo.yml ---------------------------------------------------------------

export type OwnedKeys = {
  branch: boolean;
  root: boolean;
  port: boolean;
  health: boolean;
  health_timeout: boolean;
  memory: boolean;
  cpu: boolean;
  read_only: boolean;
  databases: boolean;
  crates: boolean;
  release: boolean;
  release_timeout: boolean;
  rollback: boolean;
};

/**
 * Which settings of an app the connected file owns. The branch is owned by any app with a source;
 * every other key by being written in the file (apps.managed_fields).
 */
export function managedKeys(
  app: { configSourceId?: string | null; managedFields?: readonly string[] } | null | undefined,
): OwnedKeys {
  const m = new Set(app?.managedFields ?? []);
  return {
    branch: !!app?.configSourceId,
    root: m.has("root"),
    port: m.has("port"),
    health: m.has("health"),
    health_timeout: m.has("health_timeout"),
    memory: m.has("memory"),
    cpu: m.has("cpu"),
    read_only: m.has("read_only"),
    databases: m.has("databases"),
    crates: m.has("crates"),
    release: m.has("release"),
    release_timeout: m.has("release_timeout"),
    rollback: m.has("rollback"),
  };
}
