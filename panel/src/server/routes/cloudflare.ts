import { and, asc, eq, inArray } from "drizzle-orm";
import { Hono } from "hono";
import { bodyLimit } from "hono/body-limit";
import { z } from "zod";
import type { CfAccountPayload } from "../../shared/contracts";
import { audit } from "../audit";
import { apps, cfAccounts, db, domains, jobs, type Tx } from "../db";
import { input, isUniqueViolation } from "../http";
import { type Env, requireCan } from "../middleware";
import { ApiError } from "../rules";
import { seal } from "../seal";

// Connected Cloudflare accounts (Mode 2). The user's token is sealed here with
// the agent's public key and only the agent can open it. No handler returns
// the token, sealed or not: every select names its columns, and the response
// types below have no field for it.

const projectParam = z.object({ slug: z.string() });
const accountParam = projectParam.extend({ id: z.uuid() });

// Cloudflare API tokens are about 40 characters; the bounds are generous and
// refuse whitespace so a paste with a newline is caught. The messages are
// fixed strings: zod never echoes the value into the response.
const token = z
  .string()
  .min(20, "That doesn't look like a Cloudflare API token")
  .max(500, "That doesn't look like a Cloudflare API token")
  .regex(/^\S+$/, "The token has spaces or line breaks in it");

const connectInput = z.object({
  name: z.string().trim().min(1, "Give the account a name").max(100),
  accountId: z.string().regex(/^[0-9a-f]{32}$/, "A Cloudflare account id is 32 hex characters"),
  token,
});
const replaceInput = z.object({ token });
const disconnectInput = z.object({ confirm: z.string().max(200) });

const tooBig = bodyLimit({
  maxSize: 8 * 1024,
  onError: (c) => c.json({ error: "too_large" as const }, 413),
});

// Explicit columns: sealed_api_token and key_id are never selected here.
const columns = {
  id: cfAccounts.id,
  name: cfAccounts.name,
  accountId: cfAccounts.accountId,
  status: cfAccounts.status,
  error: cfAccounts.error,
  tunnelName: cfAccounts.tunnelName,
  zones: cfAccounts.zones,
  createdAt: cfAccounts.createdAt,
  updatedAt: cfAccounts.updatedAt,
};

type Zone = { id?: string; name?: string };

function present(r: {
  id: string;
  name: string;
  accountId: string;
  status: string;
  error: string | null;
  tunnelName: string | null;
  zones: unknown;
  createdAt: Date;
  updatedAt: Date;
}) {
  const zones = Array.isArray(r.zones) ? (r.zones as Zone[]) : [];
  return {
    id: r.id,
    name: r.name,
    accountIdLast4: r.accountId.slice(-4),
    status: r.status,
    error: r.error,
    tunnelName: r.tunnelName,
    zones: zones.map((z) => z.name).filter((n): n is string => typeof n === "string"),
    createdAt: r.createdAt,
    updatedAt: r.updatedAt,
  };
}

async function queue(
  tx: Tx,
  type: "cf_connect" | "cf_disconnect",
  projectId: string,
  userId: string,
  accountRowId: string,
) {
  const payload: CfAccountPayload = { cf_account_id: accountRowId };
  await tx.insert(jobs).values({ type, payload, projectId, requestedBy: userId });
}

async function lockAccount(tx: Tx, projectId: string, id: string) {
  const [row] = await tx
    .select({ id: cfAccounts.id, name: cfAccounts.name, status: cfAccounts.status })
    .from(cfAccounts)
    .where(and(eq(cfAccounts.id, id), eq(cfAccounts.projectId, projectId)))
    .for("update");
  if (!row) throw new ApiError(404, "not_found");
  return row;
}

export const cloudflareRoutes = new Hono<Env>()
  .get(
    "/projects/:slug/cloudflare-accounts",
    requireCan("cloudflare.manage"),
    input("param", projectParam),
    async (c) => {
      const project = c.get("project");
      const rows = await db()
        .select(columns)
        .from(cfAccounts)
        .where(eq(cfAccounts.projectId, project.id))
        .orderBy(asc(cfAccounts.createdAt));
      // Which domains a disconnect would remove, for the confirmation dialog.
      const ids = rows.map((r) => r.id);
      const used =
        ids.length === 0
          ? []
          : await db()
              .select({
                accountId: domains.cfAccountId,
                hostname: domains.hostname,
                app: apps.slug,
              })
              .from(domains)
              .innerJoin(apps, eq(apps.id, domains.appId))
              .where(inArray(domains.cfAccountId, ids))
              .orderBy(asc(domains.hostname));
      return c.json({
        accounts: rows.map((r) => ({
          ...present(r),
          domains: used
            .filter((d) => d.accountId === r.id)
            .map((d) => ({ hostname: d.hostname, app: d.app })),
        })),
      });
    },
  )
  .post(
    "/projects/:slug/cloudflare-accounts",
    requireCan("cloudflare.manage"),
    tooBig,
    input("param", projectParam),
    input("json", connectInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const body = c.req.valid("json");
      const { sealed, keyId } = await seal(body.token);
      const created = await db().transaction(async (tx) => {
        let row: { id: string } | undefined;
        try {
          [row] = await tx
            .insert(cfAccounts)
            .values({
              projectId: project.id,
              name: body.name,
              accountId: body.accountId,
              sealedApiToken: Buffer.from(sealed),
              keyId,
              status: "connecting",
              createdBy: user.id,
            })
            .returning({ id: cfAccounts.id });
        } catch (err) {
          // One Cloudflare account is connected once on the whole platform;
          // the answer never says where.
          if (isUniqueViolation(err)) throw new ApiError(409, "account_in_use");
          throw err;
        }
        if (!row) throw new Error("account insert returned no row");
        await queue(tx, "cf_connect", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "cf.connect_requested",
          target: body.name,
          metadata: { name: body.name },
        });
        return row;
      });
      return c.json({ id: created.id }, 201);
    },
  )
  .patch(
    "/projects/:slug/cloudflare-accounts/:id",
    requireCan("cloudflare.manage"),
    tooBig,
    input("param", accountParam),
    input("json", replaceInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      const { sealed, keyId } = await seal(c.req.valid("json").token);
      await db().transaction(async (tx) => {
        const row = await lockAccount(tx, project.id, p.id);
        if (row.status === "disconnecting") throw new ApiError(409, "account_disconnecting");
        await tx
          .update(cfAccounts)
          .set({
            sealedApiToken: Buffer.from(sealed),
            keyId,
            status: "connecting",
            error: null,
            updatedAt: new Date(),
          })
          .where(eq(cfAccounts.id, row.id));
        await queue(tx, "cf_connect", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "cf.token_replaced",
          target: row.name,
          metadata: { name: row.name },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  )
  .delete(
    "/projects/:slug/cloudflare-accounts/:id",
    requireCan("cloudflare.manage"),
    input("param", accountParam),
    input("json", disconnectInput),
    async (c) => {
      const user = c.get("user");
      const project = c.get("project");
      const p = c.req.valid("param");
      const body = c.req.valid("json");
      await db().transaction(async (tx) => {
        const row = await lockAccount(tx, project.id, p.id);
        // Typed confirmation: the account's name, as in the project delete.
        if (body.confirm !== row.name) throw new ApiError(400, "confirmation_mismatch");
        // Already on its way out: nothing more to queue.
        if (row.status === "disconnecting") return;
        await tx
          .update(cfAccounts)
          .set({ status: "disconnecting", error: null, updatedAt: new Date() })
          .where(eq(cfAccounts.id, row.id));
        await queue(tx, "cf_disconnect", project.id, user.id, row.id);
        await audit(tx, {
          actorId: user.id,
          projectId: project.id,
          action: "cf.disconnect_requested",
          target: row.name,
          metadata: { name: row.name },
        });
      });
      return c.json({ ok: true as const }, 202);
    },
  );
