import { and, asc, count, eq } from "drizzle-orm";
import { Hono } from "hono";
import { z } from "zod";
import type { DomainPayload } from "../../shared/contracts";
import { hostnameProblem } from "../../shared/domain-copy";
import { normalize, validate } from "../../shared/hostname";
import { appDomain, defaultHost } from "../app-live";
import { audit } from "../audit";
import { apps, cfAccounts, db, domains, jobs, type Tx } from "../db";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { ApiError, slugSchema } from "../rules";
import { findApp } from "./apps";

// At most 50 Mode 1 hostnames platform-wide. The database trigger
// is the enforcer; this number is for display.
export const SAAS_LIMIT = 50;
const PENDING_DAYS = 7;

const projectParam = z.object({ slug: z.string() });
const appParam = projectParam.extend({ app: slugSchema });
const domainParam = appParam.extend({ id: z.uuid() });

const redirectInput = z.object({ enabled: z.boolean() });

const addInput = z.object({
  hostname: z.string().min(1).max(300),
  mode: z.enum(["saas", "account"]),
  // Mode 2 only: the connected Cloudflare account that manages the name's DNS.
  cfAccountId: z.uuid().optional(),
});

// Explicit columns: the Cloudflare ids the agent keeps for itself never leave
// the server. `records` are DNS records for the user to create; not secret.
const columns = {
  id: domains.id,
  hostname: domains.hostname,
  mode: domains.mode,
  status: domains.status,
  verificationStatus: domains.verificationStatus,
  sslStatus: domains.sslStatus,
  records: domains.records,
  error: domains.error,
  lastCheckedAt: domains.lastCheckedAt,
  deadlineAt: domains.deadlineAt,
  createdAt: domains.createdAt,
  isPrimary: domains.isPrimary,
};

export type DomainRecord = { type: string; name: string; value: string };

// Set in compose when the agent has a Cloudflare platform token. The
// panel never sees the token; this is only a flag.
function cloudflareConfigured(): boolean {
  return ["1", "true"].includes((process.env.CF_CONFIGURED ?? "").toLowerCase());
}

// Postgres error code and message, whether or not drizzle wrapped the error.
function pgError(err: unknown): { code?: string; message: string } {
  const e = err as { code?: string; message?: string; cause?: { code?: string; message?: string } };
  const inner = e?.cause?.code ? e.cause : e;
  return { code: inner?.code, message: inner?.message ?? "" };
}

// Database refusals become fixed, plain codes. The "taken" one never says
// which project or app holds the name.
function refusal(err: unknown): ApiError | null {
  const { code, message } = pgError(err);
  if (code === "23505") return new ApiError(409, "name_in_use");
  if (code === "23514") {
    if (message.includes("saas hostname limit reached")) return new ApiError(409, "limit_reached");
    return new ApiError(400, "invalid_hostname", { reason: "base_domain" });
  }
  return null;
}

async function queue(
  tx: Tx,
  type: "domain_add" | "domain_verify" | "domain_remove",
  projectId: string,
  userId: string,
  domainId: string,
) {
  const payload: DomainPayload = { domain_id: domainId };
  await tx.insert(jobs).values({ type, payload, projectId, requestedBy: userId });
}

async function lockDomain(tx: Tx, projectId: string, appId: string, id: string) {
  const [row] = await tx
    .select({
      id: domains.id,
      status: domains.status,
      hostname: domains.hostname,
      mode: domains.mode,
      isPrimary: domains.isPrimary,
    })
    .from(domains)
    .where(and(eq(domains.id, id), eq(domains.appId, appId), eq(domains.projectId, projectId)))
    .for("update");
  if (!row) throw new ApiError(404, "not_found");
  return row;
}

export const domainRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/apps/:app/domains",
    requireCan("project.view"),
    input("param", appParam),
    async (c) => {
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const rows = await db()
        .select(columns)
        .from(domains)
        .where(and(eq(domains.appId, found.id), eq(domains.projectId, project.id)))
        .orderBy(asc(domains.createdAt));
      const [used] = await db()
        .select({ n: count() })
        .from(domains)
        .where(eq(domains.mode, "saas"));
      // Connected accounts of this project, for the add form's second choice.
      // Names only: nothing that could identify a token.
      const accounts = await db()
        .select({ id: cfAccounts.id, name: cfAccounts.name })
        .from(cfAccounts)
        .where(and(eq(cfAccounts.projectId, project.id), eq(cfAccounts.status, "connected")))
        .orderBy(asc(cfAccounts.createdAt));
      const [setting] = await db()
        .select({ redirectToPrimary: apps.redirectToPrimary })
        .from(apps)
        .where(eq(apps.id, found.id));
      return c.json({
        redirectToPrimary: setting?.redirectToPrimary ?? true,
        domains: rows.map((r) => ({ ...r, records: r.records as DomainRecord[] })),
        accounts,
        used: used?.n ?? 0,
        limit: SAAS_LIMIT,
        baseDomain: appDomain(),
        defaultHostname: defaultHost(found.slug),
        cloudflareConfigured: cloudflareConfigured(),
      });
    },
  )
  .post(
    "/projects/:slug/apps/:app/domains",
    requireCan("domain.manage"),
    input("param", appParam),
    input("json", addInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      if (found.status === "deleting") return c.json({ error: "app_deleting" as const }, 409);
      const body = c.req.valid("json");

      // Mode 1 needs the platform token; Mode 2 uses the account's own.
      if (body.mode === "saas" && !cloudflareConfigured()) {
        return c.json({ error: "cloudflare_not_configured" as const }, 409);
      }
      if (body.mode === "saas" && body.cfAccountId) {
        return c.json({ error: "invalid_input" as const, issues: [] }, 400);
      }
      if (body.mode === "account" && !body.cfAccountId) {
        return c.json({ error: "account_required" as const }, 400);
      }
      const n = normalize(body.hostname);
      const reason = n.ok ? validate(n.value, body.mode, appDomain()) : n.reason;
      if (!n.ok || reason) {
        const r = reason ?? "invalid";
        return c.json(
          {
            error: "invalid_hostname" as const,
            reason: r,
            message: hostnameProblem(r, appDomain()),
          },
          400,
        );
      }
      const hostname = n.value;

      // Mode 2: the account must be this project's and connected, and the name
      // must lie in a zone it sees (the agent checks again against Cloudflare).
      // A foreign or unknown account is a plain 404 that does not say which.
      let accountId: string | null = null;
      if (body.mode === "account" && body.cfAccountId) {
        const [acct] = await db()
          .select({ id: cfAccounts.id, status: cfAccounts.status, zones: cfAccounts.zones })
          .from(cfAccounts)
          .where(and(eq(cfAccounts.id, body.cfAccountId), eq(cfAccounts.projectId, project.id)));
        if (!acct) return c.json({ error: "not_found" as const }, 404);
        if (acct.status !== "connected") {
          return c.json({ error: "account_not_connected" as const }, 409);
        }
        const names = (Array.isArray(acct.zones) ? (acct.zones as Array<{ name?: string }>) : [])
          .map((z) => z.name)
          .filter((z): z is string => typeof z === "string");
        const bare = hostname.replace(/^\*\./, "");
        if (!names.some((z) => bare === z || bare.endsWith(`.${z}`))) {
          return c.json({ error: "no_zone" as const }, 400);
        }
        accountId = acct.id;
      }

      const created = await db().transaction(async (tx) => {
        let row: { id: string } | undefined;
        try {
          [row] = await tx
            .insert(domains)
            .values({
              appId: found.id,
              projectId: project.id,
              hostname,
              mode: body.mode,
              cfAccountId: accountId,
              status: "pending",
              deadlineAt: new Date(Date.now() + PENDING_DAYS * 86_400_000),
              createdBy: user.id,
            })
            .returning({ id: domains.id });
        } catch (err) {
          throw refusal(err) ?? err;
        }
        if (!row) throw new Error("domain insert returned no row");
        await queue(tx, "domain_add", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "domain.add_requested",
          target: hostname,
          metadata: { app: found.slug, hostname, mode: body.mode },
        });
        return row;
      });
      return c.json({ id: created.id, hostname }, 201);
    },
  )
  .post(
    "/projects/:slug/apps/:app/domains/:id/check",
    requireCan("domain.manage"),
    input("param", domainParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      const found = await findApp(project.id, p.app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      await db().transaction(async (tx) => {
        const row = await lockDomain(tx, project.id, found.id, p.id);
        // Mode 2 has no DNS to wait for (the agent creates the records), so
        // there is nothing to check again: remove the domain and add it anew.
        if (row.mode !== "saas" || (row.status !== "pending" && row.status !== "failed")) {
          throw new ApiError(409, "not_checkable");
        }
        await queue(tx, "domain_verify", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "domain.check_requested",
          target: row.hostname,
          metadata: { app: found.slug },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  )
  .delete(
    "/projects/:slug/apps/:app/domains/:id",
    requireCan("domain.manage"),
    input("param", domainParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      const found = await findApp(project.id, p.app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      await db().transaction(async (tx) => {
        const row = await lockDomain(tx, project.id, found.id, p.id);
        // Already on its way out: nothing more to queue.
        if (row.status === "removing") return;
        await tx
          .update(domains)
          .set({ status: "removing", updatedAt: new Date() })
          .where(eq(domains.id, row.id));
        await queue(tx, "domain_remove", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "domain.remove_requested",
          target: row.hostname,
          metadata: { app: found.slug },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  )
  // Make an active (verified) domain the primary one: the app's default address
  // redirects to it. One primary per app (partial unique index); the previous
  // one is cleared in the same transaction. Never an unverified or wildcard name.
  .put(
    "/projects/:slug/apps/:app/domains/:id/primary",
    requireCan("domain.manage"),
    input("param", domainParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      const found = await findApp(project.id, p.app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      await db().transaction(async (tx) => {
        const row = await lockDomain(tx, project.id, found.id, p.id);
        if (row.status !== "active") throw new ApiError(409, "not_verified");
        if (row.hostname.startsWith("*.")) throw new ApiError(409, "wildcard_not_allowed");
        if (!row.isPrimary) {
          await tx
            .update(domains)
            .set({ isPrimary: false, updatedAt: new Date() })
            .where(and(eq(domains.appId, found.id), eq(domains.isPrimary, true)));
          await tx
            .update(domains)
            .set({ isPrimary: true, updatedAt: new Date() })
            .where(eq(domains.id, row.id));
        }
        // domain_verify on an active domain only rewrites the app's route file.
        await queue(tx, "domain_verify", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "domain.primary_set",
          target: row.hostname,
          metadata: { app: found.slug },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  )
  .delete(
    "/projects/:slug/apps/:app/domains/:id/primary",
    requireCan("domain.manage"),
    input("param", domainParam),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      const found = await findApp(project.id, p.app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      await db().transaction(async (tx) => {
        const row = await lockDomain(tx, project.id, found.id, p.id);
        if (!row.isPrimary) throw new ApiError(409, "not_primary");
        await tx
          .update(domains)
          .set({ isPrimary: false, updatedAt: new Date() })
          .where(eq(domains.id, row.id));
        await queue(tx, "domain_verify", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "domain.primary_cleared",
          target: row.hostname,
          metadata: { app: found.slug },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  )
  // The per-app switch for the default-address redirect. It only matters while a
  // primary exists; with one, a route sync is queued so the change goes live.
  .put(
    "/projects/:slug/apps/:app/domains-redirect",
    requireCan("domain.manage"),
    input("param", appParam),
    input("json", redirectInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const found = await findApp(project.id, c.req.valid("param").app);
      if (!found) return c.json({ error: "not_found" as const }, 404);
      const { enabled } = c.req.valid("json");
      await db().transaction(async (tx) => {
        await tx
          .update(apps)
          .set({ redirectToPrimary: enabled, updatedAt: new Date() })
          .where(eq(apps.id, found.id));
        const [primary] = await tx
          .select({ id: domains.id })
          .from(domains)
          .where(and(eq(domains.appId, found.id), eq(domains.isPrimary, true)));
        if (primary) await queue(tx, "domain_verify", project.id, user.id, primary.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "domain.redirect_set",
          target: found.slug,
          metadata: { app: found.slug, enabled },
        });
      });
      return c.json({ ok: true as const, enabled }, 200);
    },
  );
