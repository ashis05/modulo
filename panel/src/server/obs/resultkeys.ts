import sodium from "libsodium-wrappers";

// Per-request result keys for observability. Like the database browser's
// (routes/dbresult.ts, which this does not touch), but a key can be opened many
// times: a live tail has one key and many sealed batches. The private half lives
// only in this process's memory. A restart loses every key on purpose: the
// results become unreadable and the user asks again.
//
// A query's key lives KEY_TTL_MS. A tail's key is renewed by `touch` while a
// stream is attached, up to MAX_LIFE_MS in all. Nothing here logs, and no error
// carries a body, a line or a key.

export const KEY_TTL_MS = 3 * 60_000;
export const MAX_LIFE_MS = 35 * 60_000; // a tail lives 30 minutes, plus a margin
export const MAX_KEYS = 2000;
// 1 MiB of JSON (what the agent fits an answer into) plus the sealed box's fixed
// overhead (a 32-byte ephemeral key and a 16-byte tag).
export const SEAL_OVERHEAD = 48;
export const MAX_SEALED_BYTES = 1024 * 1024 + SEAL_OVERHEAD;

type Entry = {
  userId: string;
  publicKey: Uint8Array;
  secretKey: Uint8Array;
  expires: number;
  hardStop: number;
};
const keys = new Map<string, Entry>();
let sweeper: ReturnType<typeof setInterval> | undefined;

function wipe(e: Entry) {
  sodium.memzero(e.secretKey);
}

export function sweepKeys(now = Date.now()): void {
  for (const [id, e] of keys) {
    if (e.expires <= now || e.hardStop <= now) {
      wipe(e);
      keys.delete(id);
    }
  }
  if (keys.size === 0 && sweeper) {
    clearInterval(sweeper);
    sweeper = undefined;
  }
}

export type PendingKey = {
  // base64 of the public key, goes into ObsRequestInput.result_key
  resultKey: string;
  // call once the request row exists
  hold: (requestId: string, userId: string) => boolean;
  // call if the request was never stored
  discard: () => void;
};

export async function newResultKey(): Promise<PendingKey> {
  await sodium.ready;
  const kp = sodium.crypto_box_keypair();
  const resultKey = sodium.to_base64(kp.publicKey, sodium.base64_variants.ORIGINAL);
  return {
    resultKey,
    hold(requestId, userId) {
      sweepKeys();
      if (keys.size >= MAX_KEYS) {
        sodium.memzero(kp.privateKey);
        return false;
      }
      const now = Date.now();
      keys.set(requestId, {
        userId,
        publicKey: kp.publicKey,
        secretKey: kp.privateKey,
        expires: now + KEY_TTL_MS,
        hardStop: now + MAX_LIFE_MS,
      });
      sweeper ??= setInterval(() => sweepKeys(), 30_000);
      sweeper.unref();
      return true;
    },
    discard() {
      sodium.memzero(kp.privateKey);
    },
  };
}

export function dropResultKey(requestId: string): void {
  const e = keys.get(requestId);
  if (e) {
    wipe(e);
    keys.delete(requestId);
  }
}

// Extends a live key's life (a tail with a stream attached). False: no such key.
export function touchResultKey(requestId: string, userId: string): boolean {
  const e = keys.get(requestId);
  const now = Date.now();
  if (!e || e.userId !== userId || e.expires <= now || e.hardStop <= now) return false;
  e.expires = Math.min(now + KEY_TTL_MS, e.hardStop);
  return true;
}

export function hasResultKey(requestId: string, userId: string): boolean {
  const e = keys.get(requestId);
  const now = Date.now();
  return !!e && e.userId === userId && e.expires > now && e.hardStop > now;
}

export type Opened<T> =
  | { kind: "ok"; body: T }
  | { kind: "lost" } // no key (restart, expiry, someone else's)
  | { kind: "too_large" }
  | { kind: "unreadable" };

// Opens one sealed body and keeps the key (a tail has many).
export async function openMany<T>(
  requestId: string,
  userId: string,
  sealed: Uint8Array,
): Promise<Opened<T>> {
  await sodium.ready;
  const e = keys.get(requestId);
  const now = Date.now();
  if (!e || e.expires <= now || e.hardStop <= now || e.userId !== userId) {
    if (e && (e.expires <= now || e.hardStop <= now)) dropResultKey(requestId);
    return { kind: "lost" };
  }
  if (sealed.length > MAX_SEALED_BYTES) return { kind: "too_large" };
  try {
    const plain = sodium.crypto_box_seal_open(sealed, e.publicKey, e.secretKey);
    const body = JSON.parse(sodium.to_string(plain)) as T;
    if (typeof body !== "object" || body === null) return { kind: "unreadable" };
    return { kind: "ok", body };
  } catch {
    return { kind: "unreadable" };
  }
}

// Opens a one-shot answer (a query) and forgets the key.
export async function openOnce<T>(
  requestId: string,
  userId: string,
  sealed: Uint8Array,
): Promise<Opened<T>> {
  const out = await openMany<T>(requestId, userId, sealed);
  dropResultKey(requestId);
  return out;
}

// Test hooks: simulate a panel restart, or look at what is held.
export function forgetAllResultKeys(): void {
  for (const e of keys.values()) wipe(e);
  keys.clear();
}
export function heldKeyCount(): number {
  return keys.size;
}
export function expireResultKey(requestId: string): void {
  const e = keys.get(requestId);
  if (e) e.expires = 0;
}
