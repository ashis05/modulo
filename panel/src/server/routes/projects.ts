import { and, eq } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import { audit } from "../audit";
import { apps, databases, db, memberships, projects } from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan, requireUser } from "../middleware";
import { actionsFor, isRole } from "../permissions";
import { ApiError, slugify, slugSchema } from "../rules";

const nameSchema = z.string().trim().min(1).max(80);
const createInput = z.object({ name: nameSchema, slug: slugSchema.optional() });

const columns = {
  id: projects.id,
  slug: projects.slug,
  name: projects.name,
  createdAt: projects.createdAt,
  updatedAt: projects.updatedAt,
};

export const projectRoutes = new Hono<Env>()
  // Projects the caller belongs to. Platform admins see all of them; their
  // role is null where they aren't members.
  .get("/projects", requireUser(), async (c) => {
    const user = c.get("user");
    const q = db()
      .select({ ...columns, role: memberships.role })
      .from(projects);
    const rows = user.isPlatformAdmin
      ? await q.leftJoin(
          memberships,
          and(eq(memberships.projectId, projects.id), eq(memberships.userId, user.id)),
        )
      : await q.innerJoin(
          memberships,
          and(eq(memberships.projectId, projects.id), eq(memberships.userId, user.id)),
        );
    return c.json({
      projects: rows
        .map((r) => ({ ...r, role: r.role && isRole(r.role) ? r.role : null }))
        .sort((a, b) => a.name.localeCompare(b.name)),
    });
  })
  .post("/projects", requireUser(), input("json", createInput), async (c) => {
    const user = c.get("user");
    const body = c.req.valid("json");
    const slug = body.slug ?? slugify(body.name);
    if (!slugSchema.safeParse(slug).success) throw new ApiError(400, "invalid_slug");
    try {
      const project = await db().transaction(async (tx) => {
        const [p] = await tx
          .insert(projects)
          .values({ slug, name: body.name, createdBy: user.id })
          .returning(columns);
        if (!p) throw new Error("project insert returned no row");
        await tx.insert(memberships).values({ projectId: p.id, userId: user.id, role: "owner" });
        await audit(tx, {
          actorId: user.id,
          projectId: p.id,
          action: "project.created",
          target: p.slug,
          metadata: { name: p.name },
        });
        return p;
      });
      return c.json({ ...project, role: "owner" as const }, 201);
    } catch (err) {
      if (isUniqueViolation(err)) throw new ApiError(409, "slug_taken");
      throw err;
    }
  })
  .get("/projects/:slug", requireCan("project.view"), (c) => {
    const role = c.get("role");
    return c.json({
      ...c.get("project"),
      role,
      actions: actionsFor(role, c.get("user").isPlatformAdmin),
    });
  })
  // Rename changes the name only; the slug is fixed for the project's life.
  .patch(
    "/projects/:slug",
    requireCan("project.rename"),
    input("json", z.object({ name: nameSchema })),
    async (c) => {
      const project = c.get("project");
      const { name } = c.req.valid("json");
      await db().transaction(async (tx) => {
        await tx
          .update(projects)
          .set({ name, updatedAt: new Date() })
          .where(eq(projects.id, project.id));
        await audit(tx, {
          actorId: c.get("user").id,
          projectId: project.id,
          action: "project.renamed",
          target: project.slug,
          metadata: { from: project.name, to: name },
        });
      });
      return c.json({ ...project, name });
    },
  )
  // The slug typed back is the "are you sure". Memberships, invites and jobs
  // go with the project (ON DELETE CASCADE). The audit row keeps the slug in
  // `target` and has no project_id, since that FK would be nulled anyway.
  .delete(
    "/projects/:slug",
    requireCan("project.delete"),
    input("json", z.object({ confirm: z.string() })),
    async (c) => {
      const project = c.get("project");
      if (c.req.valid("json").confirm !== project.slug) {
        return c.json({ error: "slug_mismatch" as const }, 400);
      }
      // Only an empty project can be deleted: its apps and databases own
      // containers, networks and volumes that only the agent can remove.
      const blocked = async (q: Pick<ReturnType<typeof db>, "select">) => {
        const [a, d] = await Promise.all([
          q.select({ slug: apps.slug }).from(apps).where(eq(apps.projectId, project.id)),
          q
            .select({ slug: databases.slug })
            .from(databases)
            .where(eq(databases.projectId, project.id)),
        ]);
        return a.length || d.length
          ? new ApiError(409, "has_apps_or_databases", {
              apps: a.map((r) => r.slug).sort(),
              databases: d.map((r) => r.slug).sort(),
            })
          : null;
      };
      try {
        await db().transaction(async (tx) => {
          // FOR UPDATE conflicts with the FOR SHARE (and the foreign key's own
          // lock) that creating an app or a database takes on this row, so a
          // create in flight is either counted here or fails after we commit.
          await tx
            .select({ id: projects.id })
            .from(projects)
            .where(eq(projects.id, project.id))
            .for("update");
          const refusal = await blocked(tx);
          if (refusal) throw refusal;
          await audit(tx, {
            actorId: c.get("user").id,
            action: "project.deleted",
            target: project.slug,
            metadata: { id: project.id, name: project.name },
          });
          await tx.delete(projects).where(eq(projects.id, project.id));
        });
      } catch (err) {
        // The RESTRICT foreign key on databases is the backstop.
        const e = err as { code?: string; cause?: { code?: string } };
        if (e?.code === "23503" || e?.cause?.code === "23503") {
          throw (await blocked(db())) ?? err;
        }
        throw err;
      }
      return c.json({ ok: true as const });
    },
  );
