import {
  CrateMaxKeyBytes,
  CrateMaxPartSize,
  CrateMaxParts,
  CratePageSize,
  CratePartSize,
  type CrateResultBody,
  CrateSingleUploadMax,
} from "@shared/contracts";
import { ApiFailure } from "./errors";

// Pure helpers and transport for the crate pages: key and path building,
// size text, what may be previewed, and the request/poll flow against the browse API.
//
// Rules this file keeps:
//  - A result (and with it every presigned URL) lives in memory only. Nothing here touches
//    localStorage, sessionStorage, the URL or the query cache.
//  - Object keys and file names are untrusted text. Nothing here turns them into HTML.
//  - A crate secret key never reaches the browser; only presigned URLs from sealed results.

// ---- sizes and quota ----------------------------------------------------------

const MiB = 1024 * 1024;

export function formatSize(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < MiB) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * MiB) return `${(n / MiB).toFixed(1)} MB`;
  return `${(n / (1024 * MiB)).toFixed(2)} GB`;
}

export function formatMb(mb: number): string {
  return mb >= 1024 ? `${+(mb / 1024).toFixed(1)} GB` : `${mb} MB`;
}

/** Size against quota as a whole percent, or null until the usage job has measured. */
export function usagePct(bytesUsed: number | null, quotaMb: number): number | null {
  if (bytesUsed === null || quotaMb <= 0) return null;
  return Math.round((bytesUsed / (quotaMb * MiB)) * 100);
}

/**
 * True when the file is clearly over what is left. The quota is approximate (Garage checks
 * it when a write starts, and the usage number lags), so this only refuses the obvious
 * case before any byte is sent; the server still decides.
 */
export function clearlyOverQuota(
  fileBytes: number,
  quotaMb: number,
  bytesUsed: number | null,
): boolean {
  if (quotaMb <= 0) return false;
  return (bytesUsed ?? 0) + fileBytes > quotaMb * MiB;
}

// ---- keys and paths -----------------------------------------------------------

const encoder = new TextEncoder();
export const keyBytes = (s: string) => encoder.encode(s).length;

function hasControl(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const n = s.charCodeAt(i);
    if (n <= 0x1f || (n >= 0x7f && n <= 0x9f)) return true;
  }
  return false;
}

/** A folder or file name typed by a person ("" and slashes are not names). */
export function nameProblem(name: string): string | null {
  if (!name.trim()) return "Enter a name.";
  if (name.includes("/")) return "A name can't contain a slash.";
  if (name === "." || name === "..") return "That name isn't allowed.";
  if (hasControl(name)) return "A name can't contain control characters.";
  if (keyBytes(name) > 255) return "That name is too long.";
  return null;
}

/** The full key of something inside a folder. `prefix` is "" or ends in "/". */
export function joinKey(prefix: string, name: string): string {
  return `${prefix}${name}`;
}

/**
 * The key for an uploaded file, or null when it can't be used. `relPath` is the file's
 * name, or "dir/name" for a dropped folder. Empty parts and "." / ".." parts are dropped
 * rather than trusted, a leading slash is never produced, and the 1024-byte cap holds.
 */
export function uploadKey(prefix: string, relPath: string): string | null {
  const parts = relPath
    .split("/")
    .filter((p) => p !== "" && p !== "." && p !== "..")
    .map((p) => p.trim())
    .filter((p) => p !== "");
  if (parts.length === 0) return null;
  const key = joinKey(prefix, parts.join("/"));
  if (key.startsWith("/") || hasControl(key) || keyBytes(key) > CrateMaxKeyBytes) return null;
  return key;
}

/** The last path segment of a key or folder prefix. */
export function baseName(key: string): string {
  const trimmed = key.endsWith("/") ? key.slice(0, -1) : key;
  const i = trimmed.lastIndexOf("/");
  return i < 0 ? trimmed : trimmed.slice(i + 1);
}

/** "a/b/" -> [{label:"a", prefix:"a/"}, {label:"b", prefix:"a/b/"}] */
export function breadcrumbs(prefix: string): { label: string; prefix: string }[] {
  const out: { label: string; prefix: string }[] = [];
  let acc = "";
  for (const seg of prefix.split("/")) {
    if (!seg) continue;
    acc += `${seg}/`;
    out.push({ label: seg, prefix: acc });
  }
  return out;
}

/** What a download should be saved as. */
export const downloadName = (key: string) => baseName(key) || "download";

// ---- preview ------------------------------------------------------------------

export type PreviewKind = "image" | "text" | "json" | "pdf";

// The allowlist: png, jpeg, gif, webp, avif, plain text, json, pdf. Never html, svg or xml.
const BY_TYPE: Record<string, PreviewKind> = {
  "image/png": "image",
  "image/jpeg": "image",
  "image/gif": "image",
  "image/webp": "image",
  "image/avif": "image",
  "text/plain": "text",
  "application/json": "json",
  "application/pdf": "pdf",
};
const BY_EXT: Record<string, PreviewKind> = {
  png: "image",
  jpg: "image",
  jpeg: "image",
  gif: "image",
  webp: "image",
  avif: "image",
  txt: "text",
  log: "text",
  json: "json",
  pdf: "pdf",
};

// Largest object shown inline: an image is fetched by the browser, text is read by script.
export const PREVIEW_MAX_IMAGE = 25 * MiB;
export const PREVIEW_MAX_TEXT = 1 * MiB;
export const PREVIEW_MAX_JSON = 1 * MiB;

/**
 * What a preview may show for this object, or null (download only). The stored content
 * type wins when it is known and not generic; otherwise the extension decides. Anything
 * else, including html, svg and xml, is download only.
 */
export function previewKind(
  key: string,
  contentType: string | undefined,
  size: number,
): PreviewKind | null {
  const type = (contentType ?? "").split(";")[0]?.trim().toLowerCase() ?? "";
  let kind: PreviewKind | undefined;
  if (type && type !== "application/octet-stream" && type !== "binary/octet-stream") {
    kind = BY_TYPE[type];
  } else {
    const name = baseName(key);
    const dot = name.lastIndexOf(".");
    kind = dot > 0 ? BY_EXT[name.slice(dot + 1).toLowerCase()] : undefined;
  }
  if (!kind) return null;
  if (kind === "image" && size > PREVIEW_MAX_IMAGE) return null;
  if (kind === "text" && size > PREVIEW_MAX_TEXT) return null;
  if (kind === "json" && size > PREVIEW_MAX_JSON) return null;
  return kind;
}

/** JSON text as indented text, or the original when it doesn't parse. Never HTML. */
export function prettyJson(text: string): string {
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch {
    return text;
  }
}

// ---- errors -------------------------------------------------------------------

export class CrateRequestError extends Error {
  constructor(
    readonly code: string,
    readonly status = 0,
    /** needs_confirm: how many objects a folder delete would remove. */
    readonly count?: number,
  ) {
    super(code);
  }
}

const MESSAGES: Record<string, string> = {
  not_found: "That crate or request no longer exists. Try again.",
  not_ready: "The crate isn't ready yet. Try again when it shows Ready.",
  too_many: "You already have 2 requests running. Wait for one to finish.",
  rate_limited: "You're going too fast. Wait a minute, then try again.",
  busy: "The server is busy with other requests. Try again in a moment.",
  timeout: "The storage service took too long to answer. Try again.",
  refused: "That isn't allowed here.",
  forbidden: "You don't have the role for that.",
  bad_request: "That request isn't valid.",
  bad_key: "That name can't be used as a file path.",
  too_large: "That is too large.",
  quota_exceeded: "The crate is over its quota. Delete some files or ask an admin to raise it.",
  garage_unavailable: "The storage service isn't reachable right now. Try again soon.",
  low_disk: "The server is low on disk space, so writes are paused.",
  no_preview: "That type of file can't be previewed. Download it instead.",
  needs_confirm: "That needs a confirmation first.",
  interrupted: "The request was interrupted. Check the crate before trying again.",
  cancelled: "The request was cancelled.",
  not_configured: "Crates aren't set up on this server yet.",
  unauthenticated: "Your session has ended. Sign in again.",
  internal: "Something went wrong on the server. Try again.",
  failed: "The request failed. Try again.",
};

export function crateErrorMessage(err: unknown): string {
  if (err instanceof CrateRequestError) return MESSAGES[err.code] ?? "Something went wrong.";
  if (err instanceof ApiFailure) {
    const m = err.body.message;
    if (typeof m === "string" && m) return m;
    return MESSAGES[err.code] ?? "Something went wrong.";
  }
  if (err instanceof TypeError) return "Can't reach the server. Check your connection.";
  return "Something went wrong. Try again.";
}

// ---- transport: POST, then poll -------------------------------------------------

type Fetch = typeof fetch;

export type Transport = {
  slug: string;
  crate: string;
  fetch?: Fetch;
  pollMs?: number;
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
};

export const POLL_FIRST_MS = 500;
export const POLL_MAX_MS = 2000;

export function pollDelay(attempt: number, first = POLL_FIRST_MS): number {
  return Math.min(POLL_MAX_MS, Math.round(first * 1.5 ** attempt));
}

const base = (t: Transport) =>
  `/api/projects/${encodeURIComponent(t.slug)}/crates/${encodeURIComponent(t.crate)}/browse`;

export function defaultSleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(new DOMException("aborted", "AbortError"));
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException("aborted", "AbortError"));
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

async function readJson(res: Response): Promise<Record<string, unknown>> {
  try {
    const body: unknown = await res.json();
    return body && typeof body === "object" ? (body as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

function failure(res: Response, body: Record<string, unknown>): CrateRequestError {
  const code = typeof body.error === "string" ? body.error : "internal";
  const count =
    typeof body.count === "number" && Number.isInteger(body.count) ? body.count : undefined;
  return new CrateRequestError(
    res.status === 429 && code === "internal" ? "too_many" : code,
    res.status,
    count,
  );
}

export async function cancelRequest(t: Transport, id: string): Promise<void> {
  try {
    await (t.fetch ?? fetch)(`${base(t)}/requests/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
      credentials: "same-origin",
    });
  } catch {
    // Best effort: the request also expires on its own.
  }
}

export type CrateReadBody =
  | { op: "list"; prefix?: string; cursor?: string; pageSize?: number }
  | { op: "search"; query: string; cursor?: string; pageSize?: number }
  | { op: "head"; key: string }
  | { op: "download"; key: string }
  | { op: "preview"; key: string };

export type CrateWriteBody =
  | { op: "mkdir"; prefix?: string; key: string }
  | {
      op: "delete";
      keys?: string[];
      deletePrefix?: boolean;
      prefix?: string;
      confirm?: number;
    }
  | { op: "upload"; key: string; contentType?: string; size: number }
  | { op: "upload_begin"; key: string; contentType?: string; size: number }
  | { op: "upload_part"; key: string; uploadId: string; parts: number[] }
  | {
      op: "upload_complete";
      key: string;
      uploadId: string;
      done: { number: number; etag: string }[];
    }
  | { op: "upload_abort"; key: string; uploadId: string };

/**
 * Sends one request and waits for its answer: the POST holds for up to 20 s; a 202 means
 * poll GET .../requests/:id. On abort the request is cancelled and this rejects with an
 * AbortError.
 */
export async function runRequest(
  t: Transport,
  kind: "read" | "write",
  body: CrateReadBody | CrateWriteBody,
  signal?: AbortSignal,
): Promise<CrateResultBody> {
  const f = t.fetch ?? fetch;
  const sleep = t.sleep ?? defaultSleep;
  let id: string | undefined;
  try {
    const res = await f(`${base(t)}/${kind}`, {
      method: "POST",
      credentials: "same-origin",
      headers: { "content-type": "application/json" },
      cache: "no-store",
      body: JSON.stringify(body),
      signal,
    });
    const first = await readJson(res);
    if (res.status === 200) return first as CrateResultBody;
    if (res.status !== 202) throw failure(res, first);
    if (typeof first.id !== "string") throw new CrateRequestError("internal", 202);
    id = first.id;
    for (let attempt = 0; ; attempt++) {
      await sleep(pollDelay(attempt, t.pollMs), signal);
      const poll = await f(`${base(t)}/requests/${encodeURIComponent(id)}`, {
        credentials: "same-origin",
        cache: "no-store",
        signal,
      });
      const data = await readJson(poll);
      if (poll.status === 200) return data as CrateResultBody;
      if (poll.status !== 202) throw failure(poll, data);
    }
  } catch (err) {
    if (signal?.aborted && id) await cancelRequest(t, id);
    throw err;
  }
}

// ---- upload: slicing, retry, parallel parts -----------------------------------

export type PartSlice = { number: number; start: number; end: number };

/**
 * The part size for a file: 16 MiB, raised in 16 MiB steps only when 10,000 parts of 16 MiB
 * would not cover it, and never above 64 MiB (Cloudflare caps one request at 100 MB).
 */
export function partSizeFor(size: number): number {
  let part = CratePartSize;
  while (part < CrateMaxPartSize && Math.ceil(size / part) > CrateMaxParts) part += CratePartSize;
  return part;
}

/** Slices [0,size) into parts numbered from 1. A part is never over 64 MiB. */
export function planParts(size: number, partSize = partSizeFor(size)): PartSlice[] {
  if (size <= 0) return [];
  if (partSize > CrateMaxPartSize || partSize < 1) throw new RangeError("bad part size");
  const out: PartSlice[] = [];
  for (let start = 0, n = 1; start < size; start += partSize, n++) {
    out.push({ number: n, start, end: Math.min(start + partSize, size) });
  }
  if (out.length > CrateMaxParts) throw new RangeError("too many parts");
  return out;
}

/** One request for files up to 16 MiB, multipart above. */
export const isSingleUpload = (size: number) => size <= CrateSingleUploadMax;

export const UPLOAD_PARALLEL = 3;
export const PART_RETRIES = 3;
export const URL_BATCH = 20;

const sleepMs = (ms: number, signal?: AbortSignal) => defaultSleep(ms, signal);

/** 0.5 s, 1 s, 2 s ... capped at 8 s. */
export const retryDelay = (attempt: number) => Math.min(8000, 500 * 2 ** attempt);

/** Whether a failed PUT is worth repeating: network trouble, throttling and server errors. */
export function retryable(err: unknown): boolean {
  if (err instanceof DOMException && err.name === "AbortError") return false;
  if (err instanceof PutError) {
    // 403 is an expired or refused URL: a fresh URL is needed, not the same one again.
    return err.status === 408 || err.status === 429 || err.status >= 500;
  }
  return err instanceof TypeError; // fetch rejected: the network
}

export class PutError extends Error {
  constructor(readonly status: number) {
    super(`put ${status}`);
  }
}

export type PutResult = { etag: string };

/**
 * PUTs one blob to a presigned URL. Sends the bytes and nothing else: no cookies, no
 * credentials, no referrer. The ETag header is what upload_complete needs.
 */
export async function putBlob(
  url: string,
  body: Blob,
  opts: { signal?: AbortSignal; contentType?: string; fetch?: Fetch } = {},
): Promise<PutResult> {
  const res = await (opts.fetch ?? fetch)(url, {
    method: "PUT",
    body,
    credentials: "omit",
    referrerPolicy: "no-referrer",
    headers: opts.contentType ? { "content-type": opts.contentType } : undefined,
    signal: opts.signal,
  });
  if (!res.ok) throw new PutError(res.status);
  const etag = res.headers.get("etag") ?? "";
  return { etag };
}

/** Runs `fn`, repeating it with a growing pause when `retryable` says so. */
export async function withRetry<T>(
  fn: (attempt: number) => Promise<T>,
  opts: {
    retries?: number;
    signal?: AbortSignal;
    sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
    onRetry?: (attempt: number, err: unknown) => void;
  } = {},
): Promise<T> {
  const retries = opts.retries ?? PART_RETRIES;
  const sleep = opts.sleep ?? sleepMs;
  for (let attempt = 0; ; attempt++) {
    try {
      return await fn(attempt);
    } catch (err) {
      if (attempt >= retries || !retryable(err)) throw err;
      opts.onRetry?.(attempt + 1, err);
      await sleep(retryDelay(attempt), opts.signal);
    }
  }
}

/** Runs `worker` over `items`, at most `limit` at a time; the first failure stops the rest. */
export async function mapParallel<T>(
  items: readonly T[],
  limit: number,
  worker: (item: T) => Promise<void>,
  signal?: AbortSignal,
): Promise<void> {
  let next = 0;
  let failed: unknown;
  let hasFailed = false;
  const run = async () => {
    while (!hasFailed && !signal?.aborted) {
      const i = next++;
      if (i >= items.length) return;
      try {
        await worker(items[i] as T);
      } catch (err) {
        if (!hasFailed) {
          hasFailed = true;
          failed = err;
        }
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, run));
  if (hasFailed) throw failed;
  if (signal?.aborted) throw new DOMException("aborted", "AbortError");
}

export type UploadDeps = {
  /** Sends a write request and returns its answer (the transport, or a fake in tests). */
  write: (body: CrateWriteBody, signal?: AbortSignal) => Promise<CrateResultBody>;
  put?: (
    url: string,
    body: Blob,
    opts: { signal?: AbortSignal; contentType?: string },
  ) => Promise<PutResult>;
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  parallel?: number;
  retries?: number;
};

export type UploadProgress = (sentBytes: number) => void;

/**
 * Uploads one file. Up to 16 MiB: one presigned PUT. Above: upload_begin, parts of 16 MiB
 * three at a time (URLs asked for in batches of 20, each part retried with a fresh URL if
 * its URL went stale), then upload_complete. Aborting stops the parts and calls
 * upload_abort so Garage drops what was already stored.
 */
export async function uploadFile(
  file: Blob,
  key: string,
  deps: UploadDeps,
  onProgress: UploadProgress,
  signal?: AbortSignal,
): Promise<void> {
  const put = deps.put ?? putBlob;
  const contentType = (file as File).type || undefined;
  const size = file.size;
  const retryOpts = { retries: deps.retries, signal, sleep: deps.sleep };

  if (isSingleUpload(size)) {
    await withRetry(async () => {
      const r = await deps.write({ op: "upload", key, contentType, size }, signal);
      if (!r.url) throw new CrateRequestError("internal");
      await put(r.url, file, { signal, contentType });
    }, retryOpts);
    onProgress(size);
    return;
  }

  const begun = await deps.write({ op: "upload_begin", key, contentType, size }, signal);
  const uploadId = begun.upload_id;
  if (!uploadId) throw new CrateRequestError("internal");

  const slices = planParts(size);
  const sent = new Map<number, number>(); // part number -> bytes counted so far
  const report = () => {
    let total = 0;
    for (const v of sent.values()) total += v;
    onProgress(total);
  };
  const etags = new Map<number, string>();
  // URLs come in batches of 20; a part that needs a fresh one asks for just its own.
  const urls = new Map<number, string>();

  const fetchUrls = async (numbers: number[]) => {
    const r = await deps.write({ op: "upload_part", key, uploadId, parts: numbers }, signal);
    for (const u of r.urls ?? []) urls.set(u.number, u.url);
  };

  try {
    for (let i = 0; i < slices.length; i += URL_BATCH) {
      const batch = slices.slice(i, i + URL_BATCH);
      await withRetry(() => fetchUrls(batch.map((s) => s.number)), retryOpts);
      await mapParallel(
        batch,
        deps.parallel ?? UPLOAD_PARALLEL,
        async (s) => {
          await withRetry(async (attempt) => {
            // A retry asks for a fresh URL: the old one may have expired or been refused.
            if (attempt > 0 || !urls.has(s.number)) await fetchUrls([s.number]);
            const url = urls.get(s.number);
            if (!url) throw new CrateRequestError("internal");
            sent.set(s.number, 0);
            const { etag } = await put(url, file.slice(s.start, s.end), { signal });
            if (!etag) throw new CrateRequestError("internal");
            etags.set(s.number, etag);
            sent.set(s.number, s.end - s.start);
            report();
          }, retryOpts);
        },
        signal,
      );
    }
    const done = slices.map((s) => ({ number: s.number, etag: etags.get(s.number) as string }));
    await deps.write({ op: "upload_complete", key, uploadId, done }, signal);
  } catch (err) {
    // Best effort, and not tied to the signal that just fired.
    await deps.write({ op: "upload_abort", key, uploadId }).catch(() => {});
    throw err;
  }
}

/** A page size that fits the server's cap. */
export const LIST_PAGE = CratePageSize;

// ---- reading a presigned text preview ------------------------------------------

export const PREVIEW_TEXT_SHOWN = 256 * 1024;

/**
 * Reads at most `max` bytes of a response as text and says whether it was cut. The body
 * is only ever decoded to a string: the caller puts it in a <pre> as text, never as HTML.
 */
export async function readTextCapped(
  res: Response,
  max = PREVIEW_TEXT_SHOWN,
): Promise<{ text: string; truncated: boolean }> {
  const reader = res.body?.getReader();
  if (!reader) {
    const t = await res.text();
    return t.length > max
      ? { text: t.slice(0, max), truncated: true }
      : { text: t, truncated: false };
  }
  const chunks: Uint8Array[] = [];
  let got = 0;
  let truncated = false;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    if (got + value.length > max) {
      chunks.push(value.slice(0, max - got));
      got = max;
      truncated = true;
      await reader.cancel().catch(() => {});
      break;
    }
    chunks.push(value);
    got += value.length;
  }
  const all = new Uint8Array(got);
  let off = 0;
  for (const c of chunks) {
    all.set(c, off);
    off += c.length;
  }
  return { text: new TextDecoder("utf-8", { fatal: false }).decode(all), truncated };
}

/** A presigned URL must be https (or the page's own scheme in development) to be used. */
export function usableUrl(u: string | undefined): u is string {
  if (!u) return false;
  try {
    const url = new URL(u);
    return url.protocol === "https:" || url.protocol === "http:";
  } catch {
    return false;
  }
}

// ---- "use it from code" ---------------------------------------------------------

/** The SDK snippet for a link's prefix. It reads the environment; it holds no key. */
export function sdkSnippet(prefix: string): string {
  const v = (s: string) => `process.env.${prefix}${s}`;
  return `import { S3Client, PutObjectCommand } from "@aws-sdk/client-s3";

// Modulo sets these at deploy time. Never put a key in your repository.
const s3 = new S3Client({
  endpoint: ${v("ENDPOINT")},
  region: ${v("REGION")},
  forcePathStyle: ${v("FORCE_PATH_STYLE")} === "true",
  credentials: {
    accessKeyId: ${v("ACCESS_KEY_ID")},
    secretAccessKey: ${v("SECRET_ACCESS_KEY")},
  },
});

await s3.send(
  new PutObjectCommand({ Bucket: ${v("BUCKET")}, Key: "hello.txt", Body: "hi" }),
);`;
}
