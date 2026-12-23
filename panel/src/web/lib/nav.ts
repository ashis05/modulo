import {
  type IconApps,
  IconArchive,
  IconBraces,
  IconBrandCloudflare,
  IconBucket,
  IconChartLine,
  IconChecklist,
  IconDatabase,
  IconDatabaseImport,
  IconFileText,
  IconGlobe,
  IconHammer,
  IconHistory,
  IconKey,
  IconLayersLinked,
  IconLayoutGrid,
  IconPlug,
  IconSettings,
  IconStack2,
  IconTable,
  IconTerminal2,
  IconUsers,
} from "@tabler/icons-react";

// One table per sidebar. The sidebar, the navbar, the route-level SectionGate
// and the tests all read these, so they cannot disagree about who sees what
// (one for the project, one for an app, one for a database).

export type NavIcon = typeof IconApps;
export type DbKind = "postgres" | "redis";

export type NavItem = {
  id: string;
  label: string;
  icon: NavIcon;
  /** Path segment under the layout's base ("" is the layout's index page). */
  seg: string;
  /** Extra segments that also light this item up (Deployments also owns the build logs pages). */
  alsoSegs?: string[];
  /** The action the page's API needs. Missing means open for every member. */
  action?: string;
  /** Database kinds that have this item. Missing means all. Items a kind lacks are hidden. */
  kinds?: DbKind[];
};

export const PROJECT_NAV: readonly NavItem[] = [
  { id: "overview", label: "Overview", icon: IconLayoutGrid, seg: "" },
  // Open to every member: a developer sees the status of their own requests.
  { id: "approvals", label: "Approvals", icon: IconChecklist, seg: "approvals" },
  {
    id: "databases",
    label: "Databases",
    icon: IconDatabase,
    seg: "databases",
    action: "database.read",
  },
  // A viewer sees the list and sizes; the file browser inside needs developer (crate.browse).
  { id: "crates", label: "Crates", icon: IconBucket, seg: "crates", action: "crate.view" },
  // Open to every member: runs and statuses only, no data.
  { id: "migrations", label: "Migrations", icon: IconDatabaseImport, seg: "migrations" },
  { id: "backups", label: "Backups", icon: IconArchive, seg: "backups", action: "backup.view" },
  { id: "members", label: "Members", icon: IconUsers, seg: "members", action: "member.manage" },
  { id: "audit", label: "Audit", icon: IconHistory, seg: "audit", action: "member.manage" },
  {
    id: "cloudflare",
    label: "Cloudflare",
    icon: IconBrandCloudflare,
    seg: "cloudflare",
    action: "cloudflare.manage",
  },
  {
    id: "settings",
    label: "Settings",
    icon: IconSettings,
    seg: "settings",
    action: "project.view",
  },
];

// No app item is gated: every member opens all nine, the pages gate their buttons.
export const APP_NAV: readonly NavItem[] = [
  { id: "overview", label: "Overview", icon: IconLayoutGrid, seg: "" },
  // Builds: the list, start and stop. A build's log page (/builds/$id) lights it too;
  // /build is the old "latest build" link and redirects to the list.
  { id: "builds", label: "Builds", icon: IconHammer, seg: "builds", alsoSegs: ["build"] },
  { id: "deployments", label: "Deployments", icon: IconLayersLinked, seg: "deployments" },
  { id: "migrations", label: "Migrations", icon: IconDatabaseImport, seg: "migrations" },
  { id: "logs", label: "Runtime logs", icon: IconTerminal2, seg: "logs" },
  { id: "metrics", label: "Metrics", icon: IconChartLine, seg: "metrics" },
  { id: "env", label: "Environment", icon: IconBraces, seg: "env" },
  { id: "domains", label: "Domains", icon: IconGlobe, seg: "domains" },
  { id: "settings", label: "Settings", icon: IconSettings, seg: "settings" },
];

// "Access" is the roles and desktop-access page; Redis "Keys" is the key browser.
export const DB_NAV: readonly NavItem[] = [
  {
    id: "tables",
    label: "Tables",
    icon: IconTable,
    seg: "tables",
    action: "database.read",
    kinds: ["postgres"],
  },
  {
    id: "console",
    label: "Console",
    icon: IconTerminal2,
    seg: "console",
    action: "database.read",
    kinds: ["postgres"],
  },
  {
    id: "keys",
    label: "Keys",
    icon: IconStack2,
    seg: "keys",
    action: "database.read",
    kinds: ["redis"],
  },
  { id: "access", label: "Access", icon: IconKey, seg: "access", action: "database.connect_read" },
  {
    id: "connect",
    label: "Connect",
    icon: IconPlug,
    seg: "connect",
    action: "database.connect_read",
  },
  { id: "logs", label: "Logs", icon: IconFileText, seg: "logs", action: "database.logs" },
  { id: "metrics", label: "Metrics", icon: IconChartLine, seg: "metrics", action: "metrics.view" },
  { id: "backups", label: "Backups", icon: IconArchive, seg: "backups", action: "backup.view" },
];

export type DbSection =
  | "tables"
  | "console"
  | "keys"
  | "access"
  | "connect"
  | "logs"
  | "metrics"
  | "backups";

export const dbNav = (kind: DbKind): NavItem[] =>
  DB_NAV.filter((i) => !i.kinds || i.kinds.includes(kind));

export const dbSectionAction = (section: string): string | undefined =>
  DB_NAV.find((i) => i.seg === section)?.action;

/** Sections whose content needs a running database. Logs, Metrics and Backups still work on a crashed one. */
export const NEEDS_READY: readonly string[] = ["tables", "console", "keys", "access", "connect"];

/** The part of a path under a layout's base, without a trailing slash: "/deployments/abc" or "". */
export function restOf(pathname: string, base: string): string {
  const p = pathname.replace(/\/+$/, "");
  return p.startsWith(base) ? p.slice(base.length) : "";
}

export function isItemActive(item: NavItem, rest: string): boolean {
  if (item.seg === "") return rest === "";
  const segs = [item.seg, ...(item.alsoSegs ?? [])];
  return segs.some((s) => rest === `/${s}` || rest.startsWith(`/${s}/`));
}

export function activeItem(items: readonly NavItem[], rest: string): NavItem | undefined {
  return items.find((i) => isItemActive(i, rest));
}

// ---- navbar ---------------------------------------------------------------------

export type AdminNavbarKey = "admin-platform" | "admin-backups" | "admin-audit" | "admin-access";
export type NavbarKey = "projects" | "apps" | "db" | "backups" | AdminNavbarKey;

/** Which navbar item a path belongs to, or null (Members, Settings, Account). */
export function navbarKey(pathname: string): NavbarKey | null {
  const p = pathname.replace(/\/+$/, "");
  const admin = ADMIN_NAVBAR.find((i) => i.path === p);
  if (admin) return admin.key;
  if (p === "/projects" || p === "/projects/new") return "projects";
  const m = /^\/projects\/[^/]+(\/.*)?$/.exec(p);
  if (!m) return null;
  const rest = m[1] ?? "";
  if (rest === "" || rest === "/apps" || rest.startsWith("/apps/")) return "apps";
  if (rest === "/databases" || rest.startsWith("/databases/")) return "db";
  if (rest === "/backups") return "backups";
  return null;
}

export type NavbarItem = {
  key: NavbarKey;
  label: string;
  /** Needs a current project (hidden off-project). */
  project: boolean;
  action?: string;
};

export const NAVBAR: readonly NavbarItem[] = [
  { key: "projects", label: "Projects", project: false },
  { key: "apps", label: "Apps", project: true, action: "project.view" },
  { key: "db", label: "Databases", project: true, action: "database.read" },
  { key: "backups", label: "Backups", project: true, action: "backup.view" },
];

/** Platform admin pages, shown in the navbar next to Projects, to platform admins only.
 *  The pages and their /api/admin routes refuse everyone else on their own (the API is
 *  the gate: requirePlatformAdmin); this only decides what the navbar shows. */
export const ADMIN_NAVBAR: readonly (NavbarItem & { key: AdminNavbarKey; path: string })[] = [
  { key: "admin-platform", label: "Overview", path: "/admin/platform", project: false },
  { key: "admin-backups", label: "Backups", path: "/admin/system-backup", project: false },
  { key: "admin-audit", label: "Audit", path: "/admin/audit", project: false },
  { key: "admin-access", label: "Access", path: "/admin/access", project: false },
];

// ---- database section redirects ---------------------------------------------------

const ALL: readonly string[] = [
  "tables",
  "console",
  "keys",
  "connect",
  "logs",
  "metrics",
  "backups",
];

/** Where a database's bare URL, an old `?tab=`, or a section the kind lacks should land.
 *  Redirects on kind only, never on permission (a locked page shows the lock and why).
 *  The one exception is the bare index of a caller who can't read: the first section
 *  they can open (Metrics). */
export function resolveDbSection(opts: {
  tab?: string | null;
  kind: DbKind;
  canRead?: boolean;
}): DbSection {
  const first: DbSection = opts.kind === "redis" ? "keys" : "tables";
  const tab = opts.tab ?? "";
  const known = ALL.includes(tab) ? tab : "";
  if (!known) return opts.canRead === false ? "metrics" : first;
  if (!opts.kind || (opts.kind === "redis" && (known === "tables" || known === "console")))
    return first;
  if (opts.kind === "postgres" && known === "keys") return first;
  return known as DbSection;
}

/** A section typed in the URL that the kind lacks: the section to send it to, else null. */
export function kindGuard(section: string, kind: DbKind): DbSection | null {
  if (kind === "redis" && (section === "tables" || section === "console")) return "keys";
  if (kind === "postgres" && section === "keys") return "tables";
  return null;
}
