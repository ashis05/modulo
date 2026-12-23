import sodium from "libsodium-wrappers";

// Per-dump keys for the SQL dump download. The panel makes an X25519 key
// pair for every dump, seals the PUBLIC half into the request (so the agent can
// seal each chunk to it) and keeps the PRIVATE half only here, in process memory.
// What the agent stores in db_dump_chunks is ciphertext nobody else can open: not
// the database, not a backup of it, not another process. A panel restart loses
// every key on purpose: a dump that was ready becomes unreadable and the user
// makes a new one.
//
// Unlike dbresult.ts (one small result, opened once) a dump is opened chunk by
// chunk, so the key stays until the dump ends. The hard cap is an hour, which is
// longer than the longest a dump can wait (the agent's 20 minute helper deadline,
// then the 10 minute link, then the 30 minute download window never all add up to
// more). Nothing here logs.

export const DUMP_KEY_TTL_MS = 60 * 60_000;
export const MAX_DUMP_KEYS = 20;

type Entry = { userId: string; publicKey: Uint8Array; secretKey: Uint8Array; expires: number };
const keys = new Map<string, Entry>();
let sweeper: ReturnType<typeof setInterval> | undefined;

function wipe(e: Entry) {
  sodium.memzero(e.secretKey);
}

function sweep(now = Date.now()) {
  for (const [id, e] of keys) {
    if (e.expires <= now) {
      wipe(e);
      keys.delete(id);
    }
  }
  if (keys.size === 0 && sweeper) {
    clearInterval(sweeper);
    sweeper = undefined;
  }
}

export type PendingDumpKey = {
  // base64 (standard) of the public key: DbDumpInput.result_key
  resultKey: string;
  // call once the dump row exists; false when too many dumps are waiting
  hold: (dumpId: string, userId: string) => boolean;
  // call if the dump was never stored
  discard: () => void;
};

export async function newDumpKey(): Promise<PendingDumpKey> {
  await sodium.ready;
  const kp = sodium.crypto_box_keypair();
  const resultKey = sodium.to_base64(kp.publicKey, sodium.base64_variants.ORIGINAL);
  return {
    resultKey,
    hold(dumpId, userId) {
      sweep();
      if (keys.size >= MAX_DUMP_KEYS) {
        sodium.memzero(kp.privateKey);
        return false;
      }
      keys.set(dumpId, {
        userId,
        publicKey: kp.publicKey,
        secretKey: kp.privateKey,
        expires: Date.now() + DUMP_KEY_TTL_MS,
      });
      sweeper ??= setInterval(() => sweep(), 60_000);
      sweeper.unref();
      return true;
    },
    discard() {
      sodium.memzero(kp.privateKey);
    },
  };
}

export function hasDumpKey(dumpId: string, userId: string): boolean {
  const e = keys.get(dumpId);
  return !!e && e.userId === userId && e.expires > Date.now();
}

export function dropDumpKey(dumpId: string): void {
  const e = keys.get(dumpId);
  if (e) {
    wipe(e);
    keys.delete(dumpId);
  }
}

// Opens one sealed chunk. null: no key (restart, expiry, someone else's) or the
// chunk does not open. The caller ends the download in both cases.
export async function openChunk(
  dumpId: string,
  userId: string,
  sealed: Uint8Array,
): Promise<Uint8Array | null> {
  await sodium.ready;
  const e = keys.get(dumpId);
  if (!e || e.userId !== userId || e.expires <= Date.now()) return null;
  try {
    return sodium.crypto_box_seal_open(sealed, e.publicKey, e.secretKey);
  } catch {
    return null;
  }
}

// Test hooks: simulate a panel restart, look at what is held, or age a key.
export function forgetAllDumpKeys(): void {
  for (const e of keys.values()) wipe(e);
  keys.clear();
}
export function heldDumpKeyCount(): number {
  return keys.size;
}
export function expireDumpKey(dumpId: string): void {
  const e = keys.get(dumpId);
  if (e) e.expires = 0;
}
