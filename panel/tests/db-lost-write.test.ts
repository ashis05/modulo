import { describe, expect, it } from "vitest";
import { DbRequestError, dbErrorMessage, lostWrite, runRequest } from "../src/web/lib/dbRequest";

const res = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
const t = (f: typeof fetch) => ({
  slug: "p",
  db: "main",
  fetch: f,
  pollMs: 1,
  sleep: async () => {},
});
const run = (f: typeof fetch, kind: "read" | "write" = "write") =>
  runRequest(t(f), kind, { op: "pg.exec" }).catch((e) => e);
const queuedThen = (status: number, body: unknown) => {
  let n = 0;
  return (async () => (n++ === 0 ? res(202, { id: "r1" }) : res(status, body))) as typeof fetch;
};

describe("a write whose answer is lost", () => {
  it("says it may have been applied when the connection drops", async () => {
    const err = await run((async () => {
      throw new TypeError("fetch failed");
    }) as typeof fetch);
    expect(err).toBeInstanceOf(DbRequestError);
    expect(err.code).toBe("write_unknown");
    expect(dbErrorMessage(err)).toContain("may have been applied");
    expect(dbErrorMessage(err)).toContain("check the data");
  });

  it("says so when the poll gets a 404 (result gone, panel restarted)", async () => {
    expect((await run(queuedThen(404, { error: "not_found" }))).code).toBe("write_unknown");
  });

  it("keeps a plain refusal as a refusal (nothing was queued)", async () => {
    expect(
      (await run((async () => res(400, { error: "needs_confirm" })) as typeof fetch)).code,
    ).toBe("needs_confirm");
    expect((await run((async () => res(503, { error: "busy" })) as typeof fetch)).code).toBe(
      "busy",
    );
  });

  it("an agent 'refused' after queueing is a refusal; a timeout is not", async () => {
    expect((await run(queuedThen(422, { error: "refused" }))).code).toBe("refused");
    expect((await run(queuedThen(422, { error: "not_configured" }))).code).toBe("not_configured");
    expect((await run(queuedThen(422, { error: "db_unreachable" }))).code).toBe("db_unreachable");
    expect(
      (await run((async () => res(422, { error: "not_configured" })) as typeof fetch)).code,
    ).toBe("not_configured");
    expect((await run(queuedThen(422, { error: "timeout" }))).code).toBe("write_unknown");
    expect((await run(queuedThen(422, { error: "interrupted" }))).code).toBe("interrupted");
  });

  it("a read keeps the plain 'run it again' message", async () => {
    const err = await run(queuedThen(404, { error: "not_found" }), "read");
    expect(err.code).toBe("not_found");
    expect(dbErrorMessage(err)).toContain("Run it again");
    expect(lostWrite(new TypeError("x"), true)).toBeInstanceOf(DbRequestError);
  });
});
