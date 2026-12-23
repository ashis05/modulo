import { and, desc, eq, inArray, sql } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import { liveInfo } from "../app-live";
import { audit } from "../audit";
import { githubAppInstallUrl, instance } from "../config";
import { apps, builds, db, githubRepos, users } from "../db";
import { gatedDeploy, needsApproval } from "../deploy-gate";
import { type BranchHead, resolveBranchHead } from "../github/branch-head";
import { branchSchema } from "../github/ref-name";
import { listConnectableRepos } from "../github/user-repos";
import { getUserGithubToken } from "../github/user-token";
import { input, isUniqueViolation } from "../http";
import { refuseManagedEdit } from "../managed";
import { type Env, requireCan, requireUser } from "../middleware";
import { limit } from "../ratelimit";
import { ApiError, slugSchema } from "../rules";

// Slugs the apps table refuses (its CHECK); mirrored so the API says why.
const RESERVED = new Set(["modulo", "edge", "www", "api", "s3"]);

// dbg- is the prefix of database gateway hostnames (apps_slug_not_gateway), so an
// app can never take one (a hostname belongs to one app only).
const GATEWAY_PREFIX = "dbg-";

const appSlug = slugSchema.refine(
  (s) => !RESERVED.has(s) && !s.startsWith(GATEWAY_PREFIX),
  "That slug is reserved",
);
const rootDir = z
  .string()
  .trim()
  .min(1)
  .max(200)
  .transform((s) => s.replace(/^(\.\/)+/, "").replace(/\/+$/, "") || ".")
  .refine((s) => !s.startsWith("/") && !s.split("/").includes(".."), "Must be a relative path");
const limits = {
  port: z.number().int().min(1).max(65535),
  cpuMillis: z.number().int().min(100).max(4000),
  memoryMb: z.number().int().min(64).max(4096),
};
const branch = branchSchema;
// Same limits as the modulo.yml parser and the apps_*_command_ok CHECKs: one line of 1 to 1024
// characters, no control characters. null clears the command.
// Also line separators and bidi marks (U+2028/2029, U+200E/F, U+202A-E, U+2066-9), which can
// make a command look different from what runs.
// biome-ignore lint/suspicious/noControlCharactersInRegex: rejecting control characters is the point
const CONTROL = /[\u0000-\u001f\u007f-\u009f\u2028\u2029\u200e\u200f\u202a-\u202e\u2066-\u2069]/;
const shellCommand = z
  .string()
  .trim()
  .min(1, "Can't be empty")
  .max(1024)
  .refine((s) => !CONTROL.test(s), "Must be one line with no control characters")
  .nullable();

const createInput = z.object({
  name: z.string().trim().min(1).max(80),
  slug: appSlug,
  repoId: z.number().int().positive(),
  productionBranch: branch,
  rootDir: rootDir.default("."),
  port: limits.port.default(8080),
  cpuMillis: limits.cpuMillis.default(500),
  memoryMb: limits.memoryMb.default(256),
});

const patchInput = z
  .object({
    productionBranch: branch,
    rootDir,
    port: limits.port,
    cpuMillis: limits.cpuMillis,
    memoryMb: limits.memoryMb,
    // null means a TCP check.
    healthPath: z
      .string()
      .trim()
      .max(199)
      .regex(/^\/\S*$/, "Must start with /")
      .nullable(),
    healthTimeoutSeconds: z.number().int().min(10).max(300),
    readOnlyRootfs: z.boolean(),
    // The release and rollback commands. They apply from the next deploy.
    releaseCommand: shellCommand,
    releaseTimeoutSeconds: z.number().int().min(30).max(1800),
    rollbackCommand: shellCommand,
  })
  .partial()
  .refine((v) => Object.keys(v).length > 0, "Nothing to change");

const appColumns = {
  id: apps.id,
  slug: apps.slug,
  name: apps.name,
  repoId: apps.repoId,
  repoFullName: githubRepos.fullName,
  productionBranch: apps.productionBranch,
  rootDir: apps.rootDir,
  port: apps.port,
  cpuMillis: apps.cpuMillis,
  memoryMb: apps.memoryMb,
  healthPath: apps.healthPath,
  healthTimeoutSeconds: apps.healthTimeoutSeconds,
  readOnlyRootfs: apps.readOnlyRootfs,
  releaseCommand: apps.releaseCommand,
  releaseTimeoutSeconds: apps.releaseTimeoutSeconds,
  rollbackCommand: apps.rollbackCommand,
  // The connected modulo.yml that owns some of these fields, if any.
  configSourceId: apps.configSourceId,
  managedFields: apps.managedFields,
  status: apps.status,
  projectId: apps.projectId,
  currentDeploymentId: apps.currentDeploymentId,
  createdAt: apps.createdAt,
  updatedAt: apps.updatedAt,
};

// Never the commit's raw payload; image_ref stays internal too.
export const buildColumns = {
  id: builds.id,
  commitSha: builds.commitSha,
  commitMessage: builds.commitMessage,
  trigger: builds.trigger,
  status: builds.status,
  mode: builds.mode,
  error: builds.error,
  createdAt: builds.createdAt,
  startedAt: builds.startedAt,
  finishedAt: builds.finishedAt,
  // A stop was asked for; the build may still be running until the agent ends it.
  cancelRequested: sql<boolean>`${builds.cancelRequestedAt} is not null`,
};

// The lists and the detail also say who asked for a manual build (a GitHub login).
const buildListColumns = { ...buildColumns, requestedByLogin: users.login };

export async function findApp(projectId: string, slug: string) {
  const [row] = await db()
    .select(appColumns)
    .from(apps)
    .innerJoin(githubRepos, eq(githubRepos.repoId, apps.repoId))
    .where(and(eq(apps.projectId, projectId), eq(apps.slug, slug)));
  return row ?? null;
}

const appParam = z.object({ slug: z.string(), app: slugSchema });

export const appRoutes = new Hono<Env>()
  .get("/github/install-url", requireUser(), (c) => c.json({ url: githubAppInstallUrl() }))
  .get(
    "/projects/:slug/github/repos",
    requireCan("app.manage"),
    input("query", z.object({ refresh: z.enum(["1"]).optional() })),
    async (c) => {
      const token = await getUserGithubToken(c.get("user").id, c.req.raw.headers);
      const repos = await listConnectableRepos(c.get("user").id, token, c.get("project").id, {
        fresh: c.req.valid("query").refresh === "1",
      });
      return c.json({ repos, installUrl: githubAppInstallUrl() });
    },
  )
  .get("/projects/:slug/apps", requireCan("project.view"), async (c) => {
    const rows = await db()
      .select(appColumns)
      .from(apps)
      .innerJoin(githubRepos, eq(githubRepos.repoId, apps.repoId))
      .where(eq(apps.projectId, c.get("project").id))
      .orderBy(apps.name);
    // The latest build of each app, for the list's status dot.
    const latest = rows.length
      ? await db()
          .selectDistinctOn([builds.appId], { appId: builds.appId, ...buildColumns })
          .from(builds)
          .where(
            inArray(
              builds.appId,
              rows.map((r) => r.id),
            ),
          )
          .orderBy(builds.appId, desc(builds.createdAt))
      : [];
    return c.json({
      apps: (await liveInfo(rows)).map((r) => ({
        ...r,
        latestBuild: latest.find((b) => b.appId === r.id) ?? null,
      })),
    });
  })
  .post("/projects/:slug/apps", requireCan("app.manage"), input("json", createInput), async (c) => {
    const user = c.get("user");
    const project = c.get("project");
    const body = c.req.valid("json");

    // Re-run the visibility check; a repoId from the client is never trusted.
    const token = await getUserGithubToken(c.get("user").id, c.req.raw.headers);
    const repos = await listConnectableRepos(user.id, token, project.id);
    if (!repos.some((r) => r.repoId === body.repoId)) throw new ApiError(400, "repo_not_available");

    try {
      const created = await db().transaction(async (tx) => {
        const [row] = await tx
          .insert(apps)
          .values({
            projectId: project.id,
            slug: body.slug,
            name: body.name,
            repoId: body.repoId,
            productionBranch: body.productionBranch,
            rootDir: body.rootDir,
            port: body.port,
            cpuMillis: body.cpuMillis,
            memoryMb: body.memoryMb,
            createdBy: user.id,
          })
          .returning({ id: apps.id });
        if (!row) throw new Error("app insert returned no row");
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "app.create",
          target: body.slug,
          metadata: { repoId: body.repoId, branch: body.productionBranch },
        });
        return row;
      });
      return c.json({ id: created.id, slug: body.slug }, 201);
    } catch (err) {
      // The unique index decides, not a pre-check, so a hostname can never have two owners.
      if (isUniqueViolation(err)) throw new ApiError(409, "slug_taken");
      throw err;
    }
  })
  .get(
    "/projects/:slug/apps/:app",
    requireCan("project.view"),
    input("param", appParam),
    async (c) => {
      const found = await findApp(c.get("project").id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const [withLive] = await liveInfo([found]);
      return c.json(withLive as NonNullable<typeof withLive>);
    },
  )
  .patch(
    "/projects/:slug/apps/:app",
    requireCan("app.manage"),
    input("param", appParam),
    input("json", patchInput),
    async (c) => {
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const changes = c.req.valid("json");
      // Fields a connected modulo.yml owns are edited in the file, not here.
      refuseManagedEdit(found, Object.keys(changes));
      await db().transaction(async (tx) => {
        await tx
          .update(apps)
          .set({ ...changes, updatedAt: new Date() })
          .where(eq(apps.id, found.id));
        await audit(tx, {
          actorId: c.get("user").id,
          projectId: project.id,
          action: "app.update",
          target: found.slug,
          metadata: { changed: Object.keys(changes) },
        });
      });
      return c.json({ ok: true as const });
    },
  )
  .get(
    "/projects/:slug/apps/:app/builds",
    requireCan("project.view"),
    input("param", appParam),
    async (c) => {
      const found = await findApp(c.get("project").id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const rows = await db()
        .select(buildListColumns)
        .from(builds)
        .leftJoin(users, eq(users.id, builds.requestedBy))
        .where(eq(builds.appId, found.id))
        .orderBy(desc(builds.createdAt))
        .limit(50);
      return c.json({ builds: rows });
    },
  )
  .get(
    "/projects/:slug/apps/:app/builds/:id",
    requireCan("project.view"),
    input("param", appParam.extend({ id: z.uuid() })),
    async (c) => {
      const { app, id } = c.req.valid("param");
      const found = await findApp(c.get("project").id, app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const [row] = await db()
        .select(buildListColumns)
        .from(builds)
        .leftJoin(users, eq(users.id, builds.requestedBy))
        .where(and(eq(builds.id, id), eq(builds.appId, found.id)));
      if (!row) return c.json({ error: "not_found" as const }, 404);
      return c.json(row);
    },
  )
  // "Build again". Queues a build; it does not deploy.
  .post(
    "/projects/:slug/apps/:app/builds",
    requireCan("deploy.trigger"),
    limit("build", "user"),
    limit("build-project", "project"),
    input("param", appParam),
    input("json", z.object({ fromBuildId: z.uuid().optional() })),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const { fromBuildId } = c.req.valid("json");

      // A request must name the commit it is for. An approver's build leaves it to the agent.
      let head: BranchHead | null = null;
      if (!fromBuildId && (await needsApproval(db(), user, project.id))) {
        const token = await getUserGithubToken(user.id, c.req.raw.headers);
        head = await resolveBranchHead(token, found.repoFullName, found.productionBranch);
      }

      const result = await db().transaction(async (tx) => {
        let sha: string | null = head?.sha ?? null;
        let message: string | null = head?.message ?? null;
        if (fromBuildId) {
          const [from] = await tx
            .select({ sha: builds.commitSha, message: builds.commitMessage })
            .from(builds)
            .where(and(eq(builds.id, fromBuildId), eq(builds.appId, found.id)));
          if (!from) throw new ApiError(404, "not_found");
          sha = from.sha;
          message = from.message;
        }
        const r = await gatedDeploy(tx, {
          actor: user,
          project,
          app: found,
          spec: { kind: "build", sha, message },
        });
        if (r.mode === "direct") {
          await audit(tx, {
            actorId: user.id,
            projectId: project.id,
            action: "build.trigger",
            target: found.slug,
            metadata: { buildId: r.id, fromBuildId: fromBuildId ?? null },
          });
        }
        return r;
      });
      if (result.mode === "requested") {
        return c.json({ requested: true as const, changeId: result.changeId }, 202);
      }
      const created = { id: result.id };
      return c.json({ id: created.id }, 201);
    },
  )
  // "Stop". Only writes the request; the agent ends a running build. A queued
  // build never started, so it is cancelled right here. Needs deploy.approve:
  // stopping is as strong as starting a build without approval.
  .post(
    "/projects/:slug/apps/:app/builds/:id/cancel",
    requireCan("deploy.approve"),
    limit("build-cancel", "user"),
    input("param", appParam.extend({ id: z.uuid() })),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const { app, id } = c.req.valid("param");
      const found = await findApp(project.id, app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const status = await db().transaction(async (tx) => {
        // The row lock orders this against the agent's finish (which locks it too).
        const [row] = await tx
          .select({
            status: builds.status,
            requested: builds.cancelRequestedAt,
          })
          .from(builds)
          .where(and(eq(builds.id, id), eq(builds.appId, found.id)))
          .for("update");
        if (!row) throw new ApiError(404, "not_found");
        if (row.status !== "queued" && row.status !== "running") {
          throw new ApiError(409, "not_running");
        }
        if (row.requested) return row.status; // already asked: nothing more to do
        const now = new Date();
        await tx
          .update(builds)
          .set({
            cancelRequestedAt: now,
            cancelRequestedBy: user.id,
            ...(row.status === "queued"
              ? { status: "cancelled" as const, finishedAt: now, error: "Build stopped" }
              : {}),
          })
          .where(eq(builds.id, id));
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "build.cancel",
          target: found.slug,
          metadata: { buildId: id, wasStatus: row.status },
        });
        return row.status;
      });
      return c.json({ id, stopping: status === "running" });
    },
  );
