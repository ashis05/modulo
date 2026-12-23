import { Hono } from "hono";
import { auth } from "./auth";
import { clientIp, trustedFromEnv, withClientIpHeader } from "./clientip";
import { csrfGuard } from "./csrf";
import { githubWebhook } from "./github/webhook";
import { securityHeaders } from "./headers";
import { requestLog } from "./log";
import { type Env, gate, requireCan } from "./middleware";
import { actionsFor, MIN_ROLE } from "./permissions";
import { limit, writeLimit } from "./ratelimit";
import { admin } from "./routes/admin";
import { adminMoves } from "./routes/admin-moves";
import { agentKeyRoutes } from "./routes/agentkey";
import { appRoutes } from "./routes/apps";
import { projectAudit } from "./routes/audit";
import { backupRoutes } from "./routes/backups";
import { buildLogRoutes } from "./routes/build-logs";
import { changeRoutes } from "./routes/changes";
import { cloudflareRoutes } from "./routes/cloudflare";
import { crateBrowserRoutes } from "./routes/crate-browser";
import { crateRoutes } from "./routes/crates";
import { cspRoutes } from "./routes/csp";
import { databaseRoutes } from "./routes/databases";
import { dbBrowserRoutes } from "./routes/db-browser";
import { dbAccessRoutes } from "./routes/dbaccess";
import { deploymentRoutes } from "./routes/deployments";
import { domainRoutes } from "./routes/domains";
import { dumpRoutes } from "./routes/dumps";
import { envRoutes } from "./routes/env";
import { instanceRoutes } from "./routes/instance";
import { invites } from "./routes/invites";
import { me } from "./routes/me";
import { members } from "./routes/members";
import { obsRoutes } from "./routes/obs";
import { platformRoutes } from "./routes/platform";
import { projectRoutes } from "./routes/projects";
import { releaseRoutes } from "./routes/releases";
import { systemBackupRoutes } from "./routes/system-backup";
import { ApiError } from "./rules";
import { withSignInContext } from "./signin";

// The API. Every route lives under /api. In production the same server
// also serves the built SPA (see main.ts).
export const api = new Hono<Env>()
  .basePath("/api")
  .use(securityHeaders)
  .use(requestLog)
  .use(clientIp(trustedFromEnv))
  .use(csrfGuard)
  .use(gate)
  // Default for every other write behind the gate, per user (ratelimit.ts).
  .use(writeLimit)
  .get("/health", (c) => c.json({ ok: true }))
  // Better Auth: sign-in, callback, session, sign-out. The callback URL is
  // /api/auth/callback/github, as registered on the GitHub App.
  .on(["GET", "POST"], "/auth/*", limit("auth", "ip"), (c) =>
    withSignInContext(() => auth().handler(withClientIpHeader(c.req.raw, c.get("clientIp")))),
  )
  // What the caller may do in this project. The SPA uses it only to disable
  // buttons; the API enforces the same table.
  .route("/", githubWebhook)
  .route("/", cspRoutes)
  .route("/", me)
  .route("/", instanceRoutes)
  .route("/", admin)
  .route("/", adminMoves)
  .route("/", projectRoutes)
  .route("/", members)
  .route("/", invites)
  .route("/", projectAudit)
  .route("/", appRoutes)
  .route("/", buildLogRoutes)
  .route("/", envRoutes)
  .route("/", deploymentRoutes)
  .route("/", changeRoutes)
  .route("/", domainRoutes)
  .route("/", cloudflareRoutes)
  .route("/", databaseRoutes)
  .route("/", dbBrowserRoutes)
  .route("/", crateRoutes)
  .route("/", crateBrowserRoutes)
  .route("/", releaseRoutes)
  .route("/", obsRoutes)
  .route("/", platformRoutes)
  .route("/", dbAccessRoutes) // DESKTOP
  .route("/", agentKeyRoutes) // DESKTOP
  .route("/", backupRoutes)
  .route("/", systemBackupRoutes)
  .route("/", dumpRoutes)
  .get("/projects/:slug/me", requireCan("project.view"), (c) => {
    const role = c.get("role");
    // minRole lets the SPA word the "Needs the <role> role" tooltip without
    // keeping its own copy of the table.
    return c.json({
      role,
      actions: actionsFor(role, c.get("user").isPlatformAdmin),
      minRole: MIN_ROLE,
    });
  });

// Domain errors thrown inside a transaction (so it rolls back) become JSON.
api.onError((err, c) => {
  if (err instanceof ApiError) {
    return c.json({ error: err.code, ...err.extra }, err.status);
  }
  console.error("unhandled", err instanceof Error ? err.message : "error");
  return c.json({ error: "internal" }, 500);
});

export type AppType = typeof api;
