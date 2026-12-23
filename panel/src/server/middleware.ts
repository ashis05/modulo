import { eq } from "drizzle-orm";
import { createMiddleware } from "hono/factory";
import { auth } from "./auth";
import { db, users } from "./db";
import { checkAccess } from "./gate";
import { type Action, allowed, findProject, MIN_ROLE, type Role, roleOf } from "./permissions";
import { enforceCap } from "./sessions";
import { deleteSessionsFor } from "./signin";

export type AuthedUser = { id: string; login: string | null; isPlatformAdmin: boolean };
export type ProjectRef = { id: string; slug: string; name: string };

// Typed context for every route behind the gate.
export type Env = {
  Variables: {
    user: AuthedUser;
    project: ProjectRef;
    role: Role | null; // null: a platform admin who isn't a member
    clientIp: string; // set early by clientip.ts: see there for what it is
    sessionId: string; // the row of the session in use (never its token)
  };
};

// Reachable without a session. Everything else under /api needs one.
const OPEN = [
  /^\/api\/auth(\/|$)/,
  /^\/api\/health$/,
  /^\/api\/github\/webhook$/,
  /^\/api\/csp-report$/,
];

// The gate on every request: session, then the allowlist/blocklist check.
export const gate = createMiddleware<Env>(async (c, next) => {
  if (OPEN.some((re) => re.test(c.req.path))) return next();

  const session = await auth().api.getSession({ headers: c.req.raw.headers });
  if (!session) return c.json({ error: "unauthenticated" as const }, 401);

  // Absolute cap: a busy session still ends 30 days after sign-in.
  if (await enforceCap(session.session.id, new Date(session.session.createdAt))) {
    return c.json({ error: "unauthenticated" as const }, 401);
  }

  const userId = session.user.id;
  const database = db();
  const access = await checkAccess(database, userId);
  if (access !== "allowed") {
    await database.transaction((tx) => deleteSessionsFor(tx, userId));
    return c.json({ error: "refused" as const, reason: access }, 401);
  }

  const [row] = await database
    .select({ login: users.login, isPlatformAdmin: users.isPlatformAdmin })
    .from(users)
    .where(eq(users.id, userId));
  if (!row) return c.json({ error: "unauthenticated" as const }, 401);
  c.set("user", { id: userId, login: row.login, isPlatformAdmin: row.isPlatformAdmin });
  c.set("sessionId", session.session.id);
  return next();
});

// Any signed-in, allowed user.
export const requireUser = () =>
  createMiddleware<Env>(async (c, next) => {
    if (!c.get("user")) return c.json({ error: "unauthenticated" as const }, 401);
    return next();
  });

export const requirePlatformAdmin = () =>
  createMiddleware<Env>(async (c, next) => {
    const user = c.get("user");
    if (!user) return c.json({ error: "unauthenticated" as const }, 401);
    if (!user.isPlatformAdmin) return c.json({ error: "forbidden" as const }, 403);
    return next();
  });

// Project routes: resolve :slug, then check the action. Non-members who
// aren't platform admins get 404, so project names don't leak.
export const requireCan = (action: Action) =>
  createMiddleware<Env>(async (c, next) => {
    const user = c.get("user");
    if (!user) return c.json({ error: "unauthenticated" as const }, 401);
    const slug = c.req.param("slug") ?? "";
    const database = db();
    const project = await findProject(database, slug);
    if (!project) return c.json({ error: "not_found" as const }, 404);
    const role = await roleOf(database, user.id, project.id);
    if (!role && !user.isPlatformAdmin) return c.json({ error: "not_found" as const }, 404);
    if (!allowed(role, user.isPlatformAdmin, action)) {
      return c.json({ error: "forbidden" as const, needs: MIN_ROLE[action] }, 403);
    }
    c.set("project", project);
    c.set("role", role);
    return next();
  });
