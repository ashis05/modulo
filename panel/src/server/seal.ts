import { eq } from "drizzle-orm";
import sodium from "libsodium-wrappers";
import { db, platformKeys } from "./db";
import { ApiError } from "./rules";

// The agent publishes its public key under this name (agent/internal/secrets).
export const AGENT_KEY_NAME = "agent-secrets";

// Cached briefly so a burst of saves is one query, but a rotated key is
// picked up within a minute.
const TTL_MS = 30_000;
let cached: { at: number; key: { keyId: string; publicKey: Uint8Array } } | undefined;

export function resetKeyCache(): void {
  cached = undefined;
}

async function agentKey() {
  if (cached && Date.now() - cached.at < TTL_MS) return cached.key;
  const [row] = await db()
    .select({ keyId: platformKeys.keyId, publicKey: platformKeys.publicKey })
    .from(platformKeys)
    .where(eq(platformKeys.name, AGENT_KEY_NAME));
  if (!row)
    throw new ApiError(503, "agent_key_missing", {
      message: "The agent hasn't published its key yet",
    });
  cached = { at: Date.now(), key: { keyId: row.keyId, publicKey: new Uint8Array(row.publicKey) } };
  return cached.key;
}

// Seals plaintext for the agent (libsodium crypto_box_seal). Only the agent's
// private key can open it. The plaintext is never logged or kept.
export async function seal(plaintext: string): Promise<{ sealed: Uint8Array; keyId: string }> {
  await sodium.ready;
  const key = await agentKey();
  return { sealed: sodium.crypto_box_seal(plaintext, key.publicKey), keyId: key.keyId };
}

// Seal many values against one key lookup.
export async function sealAll(values: string[]): Promise<{ sealed: Uint8Array[]; keyId: string }> {
  await sodium.ready;
  const key = await agentKey();
  return { sealed: values.map((v) => sodium.crypto_box_seal(v, key.publicKey)), keyId: key.keyId };
}
