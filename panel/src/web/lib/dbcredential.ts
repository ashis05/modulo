// Browser-side credentials for desktop access.
//
// The browser makes the password, derives the one-way verifier the database
// can check, seals that to the agent's public key and sends only the sealed
// blob. The password itself is returned to the caller to show once.
//
// This module never touches localStorage, sessionStorage, cookies, the URL or
// the query cache: it only returns values, and it keeps none.

const enc = new TextEncoder();

export const SCRAM_ITERATIONS = 4096;

// Plain ArrayBuffer-backed bytes, which is what WebCrypto's types want.
const bytes = (n: number): Uint8Array<ArrayBuffer> => new Uint8Array(new ArrayBuffer(n));

export function toBase64(b: Uint8Array): string {
  let s = "";
  for (const x of b) s += String.fromCharCode(x);
  return btoa(s);
}

export function fromBase64(s: string): Uint8Array<ArrayBuffer> {
  const std = s.trim().replace(/-/g, "+").replace(/_/g, "/");
  const bin = atob(std + "=".repeat((4 - (std.length % 4)) % 4));
  const out = bytes(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

export const toHex = (b: Uint8Array): string =>
  Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");

const fromHex = (h: string): Uint8Array<ArrayBuffer> => {
  const out = bytes(h.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = Number.parseInt(h.slice(i * 2, i * 2 + 2), 16);
  return out;
};

// 32 random bytes as base64url: 43 ASCII characters from [A-Za-z0-9_-], so
// SASLprep changes nothing and no tool needs the password quoted.
export function generatePassword(): string {
  const raw = crypto.getRandomValues(bytes(32));
  return toBase64(raw).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function hmac(key: Uint8Array<ArrayBuffer>, data: string): Promise<Uint8Array<ArrayBuffer>> {
  const k = await crypto.subtle.importKey("raw", key, { name: "HMAC", hash: "SHA-256" }, false, [
    "sign",
  ]);
  return new Uint8Array(await crypto.subtle.sign("HMAC", k, enc.encode(data)));
}

async function sha256(data: Uint8Array<ArrayBuffer>): Promise<Uint8Array<ArrayBuffer>> {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", data));
}

// The SCRAM-SHA-256 secret Postgres stores (RFC 5802 / 7677):
//   SCRAM-SHA-256$<iter>:<b64 salt>$<b64 StoredKey>:<b64 ServerKey>
// `salt` is a parameter only so tests can use known vectors.
export async function scramVerifier(
  password: string,
  salt: Uint8Array<ArrayBuffer> = crypto.getRandomValues(bytes(16)),
  iterations = SCRAM_ITERATIONS,
): Promise<string> {
  const pw = await crypto.subtle.importKey("raw", enc.encode(password), "PBKDF2", false, [
    "deriveBits",
  ]);
  const salted = new Uint8Array(
    await crypto.subtle.deriveBits({ name: "PBKDF2", hash: "SHA-256", salt, iterations }, pw, 256),
  );
  const clientKey = await hmac(salted, "Client Key");
  const storedKey = await sha256(clientKey);
  const serverKey = await hmac(salted, "Server Key");
  return `SCRAM-SHA-256$${iterations}:${toBase64(salt)}$${toBase64(storedKey)}:${toBase64(serverKey)}`;
}

// What Redis ACL SETUSER takes after "#": lowercase hex SHA-256 of the password.
export async function redisHash(password: string): Promise<string> {
  return toHex(await sha256(enc.encode(password)));
}

export type DbKind = "postgres" | "redis";

// The one-way value for a database kind.
export const deriveSecret = (kind: DbKind, password: string): Promise<string> =>
  kind === "redis" ? redisHash(password) : scramVerifier(password);

// crypto_box_seal to the agent's public key. Accepts base64, base64url or hex
// (32 bytes). libsodium is loaded on first use so it stays out of the main bundle.
export async function sealToAgent(plaintext: string, publicKey: string): Promise<string> {
  const { default: sodium } = await import("libsodium-wrappers");
  await sodium.ready;
  const k = /^[0-9a-fA-F]{64}$/.test(publicKey.trim())
    ? fromHex(publicKey.trim())
    : fromBase64(publicKey);
  if (k.length !== sodium.crypto_box_PUBLICKEYBYTES) throw new Error("bad_agent_key");
  return toBase64(sodium.crypto_box_seal(plaintext, k));
}

// Password -> sealed verifier, ready for PUT .../access/login.
export async function sealedCredential(
  kind: DbKind,
  password: string,
  agentPublicKey: string,
): Promise<string> {
  return sealToAgent(await deriveSecret(kind, password), agentPublicKey);
}
