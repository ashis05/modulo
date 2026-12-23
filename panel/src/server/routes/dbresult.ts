import sodium from "libsodium-wrappers";
import type { DbResultBody } from "../../shared/contracts";

// Per-request result keys for the database browser. The panel makes an
// X25519 key pair for every request, seals the PUBLIC half into the request, and
// keeps the PRIVATE half only here, in process memory. The agent seals the answer
// to the public half, so nothing in the database (or a backup of it) can ever be
// opened without this process. A restart loses every key on purpose: the result
// becomes unreadable and the user re-runs the request.
//
// Nothing here logs, and no error carries SQL, a value or a row.
// The crate browser (crate-browser.ts) uses the same map with its own body type.

export const KEY_TTL_MS = 3 * 60_000;
export const MAX_KEYS = 2000;
export const MAX_SEALED_BYTES = 3 * 1024 * 1024;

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

export type PendingKey = {
  // base64 of the public key, goes into DbRequestInput.result_key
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
      sweep();
      if (keys.size >= MAX_KEYS) {
        sodium.memzero(kp.privateKey);
        return false;
      }
      keys.set(requestId, {
        userId,
        publicKey: kp.publicKey,
        secretKey: kp.privateKey,
        expires: Date.now() + KEY_TTL_MS,
      });
      sweeper ??= setInterval(() => sweep(), 30_000);
      sweeper.unref();
      return true;
    },
    discard() {
      sodium.memzero(kp.privateKey);
    },
  };
}

// Forget the key (cancel, a failed request, or after delivery).
export function dropResultKey(requestId: string): void {
  const e = keys.get(requestId);
  if (e) {
    wipe(e);
    keys.delete(requestId);
  }
}

export type Opened<T = DbResultBody> =
  | { kind: "ok"; body: T }
  | { kind: "lost" } // no key (restart, expiry, someone else's): unreadable
  | { kind: "too_large" }
  | { kind: "unreadable" };

// Takes the key out of the map (so a result is opened at most once) and opens the
// sealed body with it.
export async function openResult<T = DbResultBody>(
  requestId: string,
  userId: string,
  sealed: Uint8Array,
): Promise<Opened<T>> {
  await sodium.ready;
  const e = keys.get(requestId);
  if (!e || e.expires <= Date.now() || e.userId !== userId) {
    dropResultKey(requestId);
    return { kind: "lost" };
  }
  keys.delete(requestId);
  try {
    if (sealed.length > MAX_SEALED_BYTES) return { kind: "too_large" };
    const plain = sodium.crypto_box_seal_open(sealed, e.publicKey, e.secretKey);
    const body = JSON.parse(sodium.to_string(plain)) as T;
    if (typeof body !== "object" || body === null) return { kind: "unreadable" };
    return { kind: "ok", body };
  } catch {
    return { kind: "unreadable" };
  } finally {
    wipe(e);
  }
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
