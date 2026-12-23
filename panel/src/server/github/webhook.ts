import { createHash, createHmac, timingSafeEqual } from "node:crypto";
import { sql } from "drizzle-orm";
import { Hono } from "hono";
import { config } from "../config";
import { db, githubDeliveries, jobs } from "../db";
import type { Env } from "../middleware";
import { consume, limited } from "../ratelimit";

// The HMAC signature is the only authentication, checked in constant time
// before anything is parsed. The route stores the delivery and queues a job;
// the agent does the rest. Nothing here logs the body, headers or secret.
// Order: body cap, HMAC, header shape, rate limit, then the work.

export const MAX_BODY = 5 * 1024 * 1024;

const SIGNATURE = /^sha256=([0-9a-f]{64})$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const EVENT = /^[a-z][a-z0-9_]{0,39}$/;

// Read the body, stopping as soon as it passes the cap. Content-Length can
// lie or be missing, so the bytes are counted as they arrive.
async function readCapped(req: Request): Promise<Buffer | null> {
  const declared = Number(req.headers.get("content-length"));
  if (Number.isFinite(declared) && declared > MAX_BODY) return null;
  if (!req.body) return Buffer.alloc(0);
  const reader = req.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > MAX_BODY) {
      await reader.cancel();
      return null;
    }
    chunks.push(value);
  }
  return Buffer.concat(chunks);
}

function validSignature(header: string | undefined, body: Buffer, secret: string): boolean {
  const match = header ? SIGNATURE.exec(header) : null;
  if (!match?.[1]) return false;
  const given = Buffer.from(match[1], "hex");
  const expected = createHmac("sha256", secret).update(body).digest();
  return given.length === expected.length && timingSafeEqual(given, expected);
}

export const githubWebhook = new Hono<Env>().post("/github/webhook", async (c) => {
  const body = await readCapped(c.req.raw);
  if (!body) return c.json({ error: "too_large" as const }, 413);

  if (!validSignature(c.req.header("x-hub-signature-256"), body, config().githubWebhookSecret)) {
    return c.json({ error: "unauthorized" as const }, 401);
  }

  // Only now is the delivery trusted.
  const deliveryId = c.req.header("x-github-delivery") ?? "";
  const event = c.req.header("x-github-event") ?? "";
  if (!UUID.test(deliveryId) || !EVENT.test(event)) {
    return c.json({ error: "bad_headers" as const }, 400);
  }

  // The limit comes AFTER the signature, so unsigned noise cannot use up the
  // quota. A valid delivery over it gets a 429, never a quiet 200: GitHub shows
  // it as failed and it can be redelivered. Only the delivery id and the event
  // name are logged, never the payload.
  const wait = consume("webhook", `ip:${c.get("clientIp") ?? "no-peer"}`);
  if (wait !== null) {
    console.warn(
      `github webhook event=${event} delivery=${deliveryId} rate_limited retry_after=${wait}`,
    );
    return limited(c, wait);
  }
  let payload: unknown;
  try {
    payload = JSON.parse(body.toString("utf8"));
  } catch {
    return c.json({ error: "bad_json" as const }, 400);
  }

  // X-GitHub-Delivery is not signed, so a captured signed body can come back with a new id.
  // A push is therefore also keyed by the SHA-256 of its raw bytes (unique index, so the
  // insert below is atomic under concurrent requests). Only pushes: other events may
  // legitimately repeat identical bodies.
  const bodySha256 = event === "push" ? createHash("sha256").update(body).digest("hex") : null;

  const queued = await db().transaction(async (tx) => {
    // No conflict target: the delivery id and the body hash are both unique, and either
    // one makes this a duplicate, answered as a duplicate delivery id always was.
    const inserted = await tx
      .insert(githubDeliveries)
      .values({ deliveryId: deliveryId.toLowerCase(), event, payload, bodySha256 })
      .onConflictDoNothing()
      .returning({ id: githubDeliveries.deliveryId });
    if (inserted.length === 0) return false;
    await tx.insert(jobs).values({
      type: "github_event",
      payload: sql`${JSON.stringify({ delivery_id: deliveryId.toLowerCase() })}::jsonb`,
    });
    return true;
  });

  console.log(
    `github webhook event=${event} delivery=${deliveryId} ${queued ? "queued" : "duplicate"}`,
  );
  if (!queued) return c.json({ ok: true as const, duplicate: true as const }, 200);
  return c.json({ ok: true as const }, 202);
});
