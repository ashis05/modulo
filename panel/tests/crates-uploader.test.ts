import { CrateMaxPartSize, CrateMaxParts, CratePartSize } from "@shared/contracts";
import { describe, expect, it } from "vitest";
import {
  type CrateWriteBody,
  isSingleUpload,
  mapParallel,
  PutError,
  partSizeFor,
  planParts,
  retryable,
  retryDelay,
  uploadFile,
  withRetry,
} from "../src/web/lib/crates";

const MiB = 1024 * 1024;
const noSleep = async () => {};
const blob = (size: number, type = "application/octet-stream") =>
  new File([new Uint8Array(size)], "f.bin", { type });

describe("slicing a file into parts", () => {
  it("uses 16 MiB parts and a short last one, numbered from 1", () => {
    const parts = planParts(40 * MiB);
    expect(parts).toEqual([
      { number: 1, start: 0, end: 16 * MiB },
      { number: 2, start: 16 * MiB, end: 32 * MiB },
      { number: 3, start: 32 * MiB, end: 40 * MiB },
    ]);
  });

  it("covers a 300 MB file with 19 parts and no gap", () => {
    const size = 300 * 1000 * 1000;
    const parts = planParts(size);
    expect(parts).toHaveLength(Math.ceil(size / CratePartSize));
    expect(parts[0]?.start).toBe(0);
    expect(parts.at(-1)?.end).toBe(size);
    for (let i = 1; i < parts.length; i++) {
      expect(parts[i]?.start).toBe(parts[i - 1]?.end);
    }
    for (const p of parts) expect(p.end - p.start).toBeLessThanOrEqual(CratePartSize);
  });

  it("an exact multiple makes no empty part, and an empty file makes none", () => {
    expect(planParts(32 * MiB)).toHaveLength(2);
    expect(planParts(0)).toEqual([]);
    expect(planParts(1)).toEqual([{ number: 1, start: 0, end: 1 }]);
  });

  it("raises the part size only to stay inside 10,000 parts, and never above 64 MiB", () => {
    expect(partSizeFor(10 * 1024 * MiB)).toBe(CratePartSize);
    const huge = CrateMaxParts * CratePartSize * 2;
    expect(partSizeFor(huge)).toBeGreaterThan(CratePartSize);
    expect(partSizeFor(huge)).toBeLessThanOrEqual(CrateMaxPartSize);
    expect(partSizeFor(Number.MAX_SAFE_INTEGER)).toBe(CrateMaxPartSize);
    expect(() => planParts(100 * MiB, CrateMaxPartSize + 1)).toThrow(RangeError);
    expect(() => planParts(CrateMaxParts * CrateMaxPartSize + 1, CrateMaxPartSize)).toThrow(
      RangeError,
    );
  });

  it("sends up to 16 MiB in one request and more as multipart", () => {
    expect(isSingleUpload(16 * MiB)).toBe(true);
    expect(isSingleUpload(16 * MiB + 1)).toBe(false);
  });
});

describe("retry", () => {
  it("retries network trouble, 429 and 5xx, not 4xx or an abort", () => {
    expect(retryable(new TypeError("fetch failed"))).toBe(true);
    expect(retryable(new PutError(500))).toBe(true);
    expect(retryable(new PutError(503))).toBe(true);
    expect(retryable(new PutError(429))).toBe(true);
    expect(retryable(new PutError(403))).toBe(false);
    expect(retryable(new PutError(400))).toBe(false);
    expect(retryable(new DOMException("x", "AbortError"))).toBe(false);
  });

  it("repeats with a growing pause, then gives up", async () => {
    const waits: number[] = [];
    let calls = 0;
    await expect(
      withRetry(
        async () => {
          calls++;
          throw new PutError(500);
        },
        { retries: 3, sleep: async (ms) => void waits.push(ms) },
      ),
    ).rejects.toBeInstanceOf(PutError);
    expect(calls).toBe(4);
    expect(waits).toEqual([retryDelay(0), retryDelay(1), retryDelay(2)]);
    expect(retryDelay(20)).toBe(8000);
  });

  it("does not repeat a refusal", async () => {
    let calls = 0;
    await expect(
      withRetry(
        async () => {
          calls++;
          throw new PutError(403);
        },
        { sleep: noSleep },
      ),
    ).rejects.toBeInstanceOf(PutError);
    expect(calls).toBe(1);
  });

  it("stops at the first failure and runs at most `limit` at once", async () => {
    let live = 0;
    let peak = 0;
    await mapParallel([1, 2, 3, 4, 5, 6, 7], 3, async () => {
      live++;
      peak = Math.max(peak, live);
      await new Promise((r) => setTimeout(r, 2));
      live--;
    });
    expect(peak).toBe(3);

    const seen: number[] = [];
    await expect(
      mapParallel([1, 2, 3, 4, 5, 6], 1, async (n) => {
        seen.push(n);
        if (n === 2) throw new Error("boom");
      }),
    ).rejects.toThrow("boom");
    expect(seen).toEqual([1, 2]);
  });
});

// A fake storage and a fake panel API.
function rig(opts: { failPart?: (n: number, attempt: number) => number | null } = {}) {
  const writes: CrateWriteBody[] = [];
  const puts: { url: string; size: number }[] = [];
  let live = 0;
  let peak = 0;
  const attempts = new Map<number, number>();
  const write = async (body: CrateWriteBody) => {
    writes.push(body);
    if (body.op === "upload") return { url: "https://s3.test/single" };
    if (body.op === "upload_begin") return { upload_id: "U1" };
    if (body.op === "upload_part") {
      return {
        urls: body.parts.map((n) => ({
          number: n,
          url: `https://s3.test/part/${n}?v=${writes.length}`,
        })),
      };
    }
    return {};
  };
  const put = async (url: string, body: Blob) => {
    puts.push({ url, size: body.size });
    const m = /part\/(\d+)/.exec(url);
    if (!m) return { etag: '"single"' };
    const n = Number(m[1]);
    const attempt = (attempts.get(n) ?? 0) + 1;
    attempts.set(n, attempt);
    live++;
    peak = Math.max(peak, live);
    await new Promise((r) => setTimeout(r, 3));
    live--;
    const fail = opts.failPart?.(n, attempt);
    if (fail) throw new PutError(fail);
    return { etag: `"e${n}"` };
  };
  return { writes, puts, write, put, peak: () => peak };
}

describe("uploading a file", () => {
  it("sends a small file as one presigned PUT, with no multipart calls", async () => {
    const r = rig();
    const sent: number[] = [];
    await uploadFile(
      blob(5 * MiB, "image/png"),
      "a/b.png",
      { write: r.write, put: r.put, sleep: noSleep },
      (n) => sent.push(n),
    );
    expect(r.writes.map((w) => w.op)).toEqual(["upload"]);
    expect(r.writes[0]).toMatchObject({ key: "a/b.png", size: 5 * MiB, contentType: "image/png" });
    expect(r.puts).toHaveLength(1);
    expect(sent.at(-1)).toBe(5 * MiB);
  });

  it("slices a large file, uploads 3 parts at a time, then completes in order", async () => {
    const r = rig();
    const sent: number[] = [];
    const size = 100 * MiB; // 7 parts
    await uploadFile(blob(size), "big.bin", { write: r.write, put: r.put, sleep: noSleep }, (n) =>
      sent.push(n),
    );
    const ops = r.writes.map((w) => w.op);
    expect(ops[0]).toBe("upload_begin");
    expect(ops).toContain("upload_part");
    expect(ops.at(-1)).toBe("upload_complete");
    expect(ops).not.toContain("upload_abort");
    expect(r.puts.map((p) => p.size).reduce((a, b) => a + b, 0)).toBe(size);
    expect(r.puts.every((p) => p.size <= CratePartSize)).toBe(true);
    expect(r.peak()).toBeLessThanOrEqual(3);
    expect(r.peak()).toBeGreaterThan(1);
    const done = r.writes.at(-1);
    expect(done).toMatchObject({ op: "upload_complete", uploadId: "U1" });
    if (done?.op === "upload_complete") {
      expect(done.done.map((d) => d.number)).toEqual([1, 2, 3, 4, 5, 6, 7]);
      expect(done.done[2]?.etag).toBe('"e3"');
    }
    expect(sent.at(-1)).toBe(size);
  });

  it("asks for part URLs in batches of 20", async () => {
    const r = rig();
    await uploadFile(
      blob(40 * 16 * MiB + 1),
      "x",
      { write: r.write, put: r.put, sleep: noSleep, parallel: 8 },
      () => {},
    );
    const asks = r.writes.filter((w) => w.op === "upload_part");
    expect(asks.length).toBeGreaterThanOrEqual(3); // 41 parts: 20 + 20 + 1
    expect(asks.every((a) => a.op === "upload_part" && a.parts.length <= 20)).toBe(true);
  }, 30000);

  it("retries a failed part with a fresh URL, and still completes", async () => {
    const r = rig({ failPart: (n, attempt) => (n === 2 && attempt === 1 ? 500 : null) });
    await uploadFile(
      blob(48 * MiB),
      "r.bin",
      { write: r.write, put: r.put, sleep: noSleep },
      () => {},
    );
    const part2 = r.puts.filter((p) => p.url.includes("/part/2?"));
    expect(part2).toHaveLength(2);
    expect(new Set(part2.map((p) => p.url)).size).toBe(2); // a new URL for the retry
    expect(r.writes.at(-1)?.op).toBe("upload_complete");
  });

  it("aborts the multipart upload when a part keeps failing", async () => {
    const r = rig({ failPart: (n) => (n === 1 ? 500 : null) });
    await expect(
      uploadFile(
        blob(48 * MiB),
        "bad.bin",
        { write: r.write, put: r.put, sleep: noSleep, retries: 1 },
        () => {},
      ),
    ).rejects.toBeInstanceOf(PutError);
    const last = r.writes.at(-1);
    expect(last).toMatchObject({ op: "upload_abort", key: "bad.bin", uploadId: "U1" });
    expect(r.writes.some((w) => w.op === "upload_complete")).toBe(false);
  });

  it("cancel (abort) sends upload_abort and stops", async () => {
    const r = rig();
    const ctl = new AbortController();
    let n = 0;
    const put = async (url: string, body: Blob) => {
      if (++n === 2) ctl.abort();
      return r.put(url, body);
    };
    await expect(
      uploadFile(
        blob(100 * MiB),
        "c.bin",
        { write: r.write, put, sleep: noSleep },
        () => {},
        ctl.signal,
      ),
    ).rejects.toBeInstanceOf(DOMException);
    expect(r.writes.at(-1)?.op).toBe("upload_abort");
  });
});
