import { createHmac, randomUUID } from "node:crypto";
import { api } from "@server/app";
import { db, githubDeliveries, jobs } from "@server/db";
import { eq, sql } from "drizzle-orm";
import { describe, expect, it } from "vitest";

const SECRET = "test-webhook-secret";
const sign = (body: string | Buffer, secret = SECRET) =>
  `sha256=${createHmac("sha256", secret).update(body).digest("hex")}`;

function post(body: string | Buffer, headers: Record<string, string> = {}) {
  return api.request("/api/github/webhook", {
    method: "POST",
    body: typeof body === "string" ? body : new Uint8Array(body),
    headers,
  });
}

const deliveryCount = async (id: string) =>
  (await db().select().from(githubDeliveries).where(eq(githubDeliveries.deliveryId, id))).length;
const jobCount = async (id: string) =>
  (
    await db()
      .select({ id: jobs.id })
      .from(jobs)
      .where(sql`${jobs.type} = 'github_event' AND ${jobs.payload}->>'delivery_id' = ${id}`)
  ).length;

// Every default body is unique: identical push bodies are deduplicated.
function valid(body = JSON.stringify({ zen: "hi", n: randomUUID() }), event = "push") {
  const id = randomUUID();
  return {
    id,
    body,
    headers: {
      "x-hub-signature-256": sign(body),
      "x-github-delivery": id,
      "x-github-event": event,
    },
  };
}

describe("POST /api/github/webhook", () => {
  it("accepts a valid delivery: 202, one row, one job, no session needed", async () => {
    const d = valid();
    const res = await post(d.body, d.headers);
    expect(res.status).toBe(202);
    expect(await deliveryCount(d.id)).toBe(1);
    expect(await jobCount(d.id)).toBe(1);
  });

  it("treats a replay as a no-op: 200, still one row and one job", async () => {
    const d = valid();
    expect((await post(d.body, d.headers)).status).toBe(202);
    const again = await post(d.body, d.headers);
    expect(again.status).toBe(200);
    expect(await again.json()).toEqual({ ok: true, duplicate: true });
    expect(await deliveryCount(d.id)).toBe(1);
    expect(await jobCount(d.id)).toBe(1);
  });

  it("rejects a bad signature: 401, nothing stored", async () => {
    const d = valid();
    const res = await post(d.body, { ...d.headers, "x-hub-signature-256": sign(d.body, "wrong") });
    expect(res.status).toBe(401);
    expect(await deliveryCount(d.id)).toBe(0);
    expect(await jobCount(d.id)).toBe(0);
  });

  it("rejects a signature over a different body", async () => {
    const d = valid();
    const res = await post(d.body, { ...d.headers, "x-hub-signature-256": sign("other body") });
    expect(res.status).toBe(401);
    expect(await deliveryCount(d.id)).toBe(0);
  });

  it("rejects a missing signature header", async () => {
    const d = valid();
    const { "x-hub-signature-256": _drop, ...rest } = d.headers;
    expect((await post(d.body, rest)).status).toBe(401);
    expect(await deliveryCount(d.id)).toBe(0);
  });

  it("rejects a malformed signature (short, not hex, no prefix)", async () => {
    const d = valid();
    for (const bad of [
      "sha256=abcd",
      `sha256=${"z".repeat(64)}`,
      sign(d.body).slice(7),
      "sha1=abc",
    ]) {
      const res = await post(d.body, { ...d.headers, "x-hub-signature-256": bad });
      expect(res.status).toBe(401);
    }
  });

  it("does not parse the body before verifying: invalid JSON with a bad signature is 401", async () => {
    const res = await post("{not json", {
      "x-hub-signature-256": sign("{not json", "wrong"),
      "x-github-delivery": randomUUID(),
      "x-github-event": "push",
    });
    expect(res.status).toBe(401);
  });

  it("returns 400 for invalid JSON that is correctly signed", async () => {
    const body = "{not json";
    const res = await post(body, {
      "x-hub-signature-256": sign(body),
      "x-github-delivery": randomUUID(),
      "x-github-event": "push",
    });
    expect(res.status).toBe(400);
  });

  it("returns 400 for a bad delivery id or event name after a good signature", async () => {
    const d = valid();
    expect((await post(d.body, { ...d.headers, "x-github-delivery": "nope" })).status).toBe(400);
    expect((await post(d.body, { ...d.headers, "x-github-event": "Push!" })).status).toBe(400);
  });

  it("rejects a body over 5 MB with 413, by Content-Length or by counting", async () => {
    const big = Buffer.alloc(5 * 1024 * 1024 + 1, 97);
    const d = valid();
    const declared = await post(big, { ...d.headers, "content-length": String(big.length) });
    expect(declared.status).toBe(413);

    // No Content-Length: a streamed body that keeps going.
    const chunk = Buffer.alloc(1024 * 1024, 97);
    let sent = 0;
    const stream = new ReadableStream<Uint8Array>({
      pull(controller) {
        if (sent++ >= 8) return controller.close();
        controller.enqueue(chunk);
      },
    });
    const res = await api.request("/api/github/webhook", {
      method: "POST",
      body: stream,
      headers: d.headers,
      // @ts-expect-error Node's fetch needs this for stream bodies
      duplex: "half",
    });
    expect(res.status).toBe(413);
    expect(await deliveryCount(d.id)).toBe(0);
  });

  it("ignores a captured signed push body sent again with a new delivery id", async () => {
    const d = valid();
    expect((await post(d.body, d.headers)).status).toBe(202);
    const newId = randomUUID();
    const replay = await post(d.body, { ...d.headers, "x-github-delivery": newId });
    expect(replay.status).toBe(200);
    expect(await replay.json()).toEqual({ ok: true, duplicate: true });
    expect(await deliveryCount(newId)).toBe(0);
    expect(await jobCount(newId)).toBe(0);
    expect(await jobCount(d.id)).toBe(1);
    // GitHub's own redelivery keeps the delivery id: still the same duplicate answer.
    const redelivered = await post(d.body, d.headers);
    expect(redelivered.status).toBe(200);
    expect(await redelivered.json()).toEqual({ ok: true, duplicate: true });
  });

  it("queues one job when the same body arrives twice at the same time", async () => {
    const d = valid();
    const ids = [randomUUID(), randomUUID(), randomUUID(), randomUUID()];
    const rs = await Promise.all(
      ids.map((id) => post(d.body, { ...d.headers, "x-github-delivery": id })),
    );
    expect(rs.map((r) => r.status).sort()).toEqual([200, 200, 200, 202]);
    let queued = 0;
    for (const id of ids) queued += await jobCount(id);
    expect(queued).toBe(1);
  });

  it("does not need a valid signature to be ignored, and a bad one stores no hash", async () => {
    const d = valid();
    const bad = await post(d.body, { ...d.headers, "x-hub-signature-256": sign(d.body, "wrong") });
    expect(bad.status).toBe(401);
    // The unsigned attempt did not use up the body: the real delivery is still accepted.
    expect((await post(d.body, d.headers)).status).toBe(202);
  });

  it("only push events are deduplicated by body: other events may repeat", async () => {
    const body = JSON.stringify({ action: "added", n: randomUUID() });
    const a = valid(body, "installation_repositories");
    const b = valid(body, "installation_repositories");
    expect((await post(a.body, a.headers)).status).toBe(202);
    expect((await post(b.body, b.headers)).status).toBe(202);
    expect(await jobCount(a.id)).toBe(1);
    expect(await jobCount(b.id)).toBe(1);
  });

  it("is POST only", async () => {
    const res = await api.request("/api/github/webhook", { method: "GET" });
    expect([404, 405]).toContain(res.status);
  });
});
