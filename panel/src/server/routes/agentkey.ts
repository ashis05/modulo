import { eq } from "drizzle-orm";
import { Hono } from "hono";
import { db, memberships, platformKeys } from "../db";
import { type Env, requireUser } from "../middleware";
import { AGENT_KEY_NAME } from "../seal";
import type { AgentKeyResult } from "./dbaccess";

// DESKTOP (separable): the agent's PUBLIC key, so the browser can seal the
// verifier it makes. Never a private key; the panel does not hold one.
export async function currentAgentKey(): Promise<AgentKeyResult | null> {
  const [row] = await db()
    .select({ keyId: platformKeys.keyId, publicKey: platformKeys.publicKey })
    .from(platformKeys)
    .where(eq(platformKeys.name, AGENT_KEY_NAME));
  if (!row) return null;
  return { keyId: row.keyId, publicKey: Buffer.from(row.publicKey).toString("base64") };
}

// Any signed-in project member (or a platform admin).
export const agentKeyRoutes = new Hono<Env>().get(
  "/platform/agent-key",
  requireUser(),
  async (c) => {
    const user = c.get("user");
    if (!user.isPlatformAdmin) {
      const [m] = await db()
        .select({ id: memberships.id })
        .from(memberships)
        .where(eq(memberships.userId, user.id))
        .limit(1);
      if (!m) return c.json({ error: "forbidden" as const }, 403);
    }
    const key = await currentAgentKey();
    if (!key) return c.json({ error: "agent_key_missing" as const }, 503);
    c.header("cache-control", "no-store");
    return c.json(key, 200);
  },
);
