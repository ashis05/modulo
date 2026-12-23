import { and, asc, eq, gt } from "drizzle-orm";
import { Hono } from "hono";
import { streamSSE } from "hono/streaming";
import { z } from "zod";
import { buildLogLines, builds, db } from "../db";
import { logHub, MAX_STREAMS } from "../github/log-hub";
import { input } from "../http";
import { type Env, requireCan } from "../middleware";
import { slugSchema } from "../rules";
import { findApp } from "./apps";

const BATCH = 500;
const KEEPALIVE_MS = 15_000;
const FINISHED = new Set(["succeeded", "failed", "cancelled", "timed_out"]);

// Last-Event-ID is the seq of the last line the browser got.
const lastEventId = z.coerce.number().int().min(-1).max(2_147_483_647);

export const buildLogRoutes = new Hono<Env>().get(
  "/projects/:slug/apps/:app/builds/:id/logs",
  requireCan("project.view"),
  input("param", z.object({ slug: z.string(), app: slugSchema, id: z.uuid() })),
  async (c) => {
    const { app, id } = c.req.valid("param");
    const found = await findApp(c.get("project").id, app);
    if (!found) return c.json({ error: "not_found" as const }, 404);
    const [build] = await db()
      .select({ id: builds.id })
      .from(builds)
      .where(and(eq(builds.id, id), eq(builds.appId, found.id)));
    if (!build) return c.json({ error: "not_found" as const }, 404);

    const header = c.req.header("last-event-id");
    const parsed = header === undefined ? null : lastEventId.safeParse(header);
    let last = parsed?.success ? parsed.data : -1;

    if (logHub.open >= MAX_STREAMS) return c.json({ error: "too_many_streams" as const }, 503);
    logHub.open++;
    let released = false;
    const release = () => {
      if (!released) {
        released = true;
        logHub.open--;
      }
    };

    c.header("X-Accel-Buffering", "no");
    return streamSSE(
      c,
      async (stream) => {
        let aborted = false;
        let wakeUp: (() => void) | null = null;
        let pending = false;
        const wake = () => {
          pending = true;
          wakeUp?.();
        };
        let unsubscribe: (() => void) | null = null;
        stream.onAbort(() => {
          aborted = true;
          wakeUp?.();
        });

        try {
          // Subscribe first, then replay: no line falls between the two.
          unsubscribe = await logHub.subscribe(id, wake);

          while (!aborted) {
            pending = false;
            // Status first: lines are all written before the build is marked
            // finished, so a finished status read before the lines means the
            // drain below sees everything.
            const [row] = await db()
              .select({ status: builds.status, error: builds.error })
              .from(builds)
              .where(eq(builds.id, id));
            if (!row) break;

            for (;;) {
              const lines = await db()
                .select({ seq: buildLogLines.seq, ts: buildLogLines.ts, line: buildLogLines.line })
                .from(buildLogLines)
                .where(and(eq(buildLogLines.buildId, id), gt(buildLogLines.seq, last)))
                .orderBy(asc(buildLogLines.seq))
                .limit(BATCH);
              for (const l of lines) {
                if (aborted) return;
                await stream.writeSSE({
                  id: String(l.seq),
                  data: JSON.stringify({ seq: l.seq, ts: l.ts, line: l.line }),
                });
                last = l.seq;
              }
              if (lines.length < BATCH) break;
            }

            if (FINISHED.has(row.status)) {
              await stream.writeSSE({
                event: "end",
                data: JSON.stringify({ status: row.status, error: row.error }),
              });
              break;
            }

            if (!pending && !aborted) {
              await new Promise<void>((resolve) => {
                const timer = setTimeout(resolve, KEEPALIVE_MS);
                wakeUp = () => {
                  clearTimeout(timer);
                  resolve();
                };
              });
              wakeUp = null;
              if (!pending && !aborted) await stream.write(": keepalive\n\n");
            }
          }
        } finally {
          unsubscribe?.();
          release();
        }
      },
      async () => {
        // A write failed (the client is gone): nothing to send.
        release();
      },
    );
  },
);
