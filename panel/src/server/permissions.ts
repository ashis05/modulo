import { and, eq } from "drizzle-orm";
import { type DB, memberships, projects, type Tx } from "./db";

// Roles, lowest to highest. The names match the CHECK on memberships.role.
export const ROLES = ["viewer", "developer", "admin", "owner"] as const;
export type Role = (typeof ROLES)[number];

// The one permission table: action -> minimum role. Add an action here and nowhere else.
export const MIN_ROLE = {
  "project.view": "viewer", // apps, deployments
  // Observability: everyone in a project reads app logs and metrics.
  "logs.view": "viewer", // an app's runtime logs (live and history), crash last-lines
  "metrics.view": "viewer", // CPU, memory and network graphs, crash facts, for apps and databases
  "database.logs": "developer", // a database's logs and crash lines: Postgres logs failing statements with their data
  "deploy.trigger": "developer", // redeploy, rollback
  "env.edit": "developer", // env vars
  "database.add": "developer",
  "database.link": "developer", // link, unlink, redeploy linked apps
  "database.restart": "developer",
  "database.rotate": "admin", // password rotation
  "database.delete": "owner", // typed confirmation; platform admins pass every check
  "database.read": "developer", // schema, rows, count, read-mode console, Redis scan and get
  "database.write": "admin", // write-mode statements, Redis delete and expire
  // DESKTOP (separable): personal logins and access windows.
  "database.connect_read": "developer",
  "database.connect_write": "admin",
  "database.access_manage": "owner", // list all logins and windows, close or remove anyone's
  // Crates: browsing is developer and up (crates can hold private
  // user data), and only an admin rotates a key.
  "crate.view": "viewer", // list, sizes, link names, the non-secret "use it from code" values
  "crate.browse": "developer", // list, preview, download
  "crate.upload": "developer", // upload, new folder
  "crate.delete_object": "developer", // delete files and folders
  "crate.add": "developer",
  "crate.link": "developer", // link, unlink, redeploy linked apps
  "crate.rotate": "admin", // rotate a link's key
  "crate.quota": "admin", // change a quota
  "crate.delete": "owner", // typed name; platform admins pass every check
  // Backups.
  "backup.view": "developer", // whether backups are set up, the list of backups, the last error code
  "backup.manage": "admin", // the bucket, the key, test the connection, back up now
  "backup.restore": "admin", // restore a backup (needs the private key)
  "database.dump": "admin", // download a plain SQL dump
  "deploy.approve": "admin", // approve a change request; deploying without one
  "app.manage": "admin", // create and delete apps, change limits
  "domain.manage": "admin",
  "project.rename": "admin",
  "member.manage": "admin", // members, invites
  "cloudflare.manage": "admin", // connected Cloudflare accounts
  "project.delete": "owner",
  "project.transfer": "owner",
} as const satisfies Record<string, Role>;

export type Action = keyof typeof MIN_ROLE;
export const ACTIONS = Object.keys(MIN_ROLE) as Action[];

// What a request about observability needs, from its kind AND its target. The
// agent re-checks with the same table (authz.ObsAction in Go). Logs of a database
// are stricter than logs of an app; metrics are the same for both.
export type ObsKind = "logs" | "metrics" | "tail";
export type ObsTarget = "app" | "database";

export function obsAction(kind: ObsKind, target: ObsTarget): Action {
  if (kind === "metrics") return "metrics.view";
  return target === "database" ? "database.logs" : "logs.view";
}

// The last lines kept with a crash are log text, so they need the logs action;
// the exit code, kind and time of a crash are facts (metrics.view).
export function crashLinesAction(target: ObsTarget): Action {
  return target === "database" ? "database.logs" : "logs.view";
}

export function isRole(value: string): value is Role {
  return (ROLES as readonly string[]).includes(value);
}

// Pure core. Platform admins can do everything; no role means no access.
export function allowed(role: Role | null, isAdmin: boolean, action: Action): boolean {
  if (isAdmin) return true;
  if (!role) return false;
  return ROLES.indexOf(role) >= ROLES.indexOf(MIN_ROLE[action]);
}

export function actionsFor(role: Role | null, isAdmin: boolean): Action[] {
  return ACTIONS.filter((a) => allowed(role, isAdmin, a));
}

export type Actor = { id: string; isPlatformAdmin: boolean };

export async function roleOf(q: DB | Tx, userId: string, projectId: string): Promise<Role | null> {
  const [row] = await q
    .select({ role: memberships.role })
    .from(memberships)
    .where(and(eq(memberships.projectId, projectId), eq(memberships.userId, userId)));
  return row && isRole(row.role) ? row.role : null;
}

// can(user, project, action): the single check behind every project route.
export async function can(
  q: DB | Tx,
  user: Actor,
  projectId: string,
  action: Action,
): Promise<boolean> {
  if (user.isPlatformAdmin) return true;
  return allowed(await roleOf(q, user.id, projectId), false, action);
}

export async function findProject(q: DB | Tx, slug: string) {
  const [row] = await q
    .select({ id: projects.id, slug: projects.slug, name: projects.name })
    .from(projects)
    .where(eq(projects.slug, slug));
  return row ?? null;
}
