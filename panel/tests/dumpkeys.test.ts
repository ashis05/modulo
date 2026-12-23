import sodium from "libsodium-wrappers";
import { beforeEach, describe, expect, it } from "vitest";
import {
  dropDumpKey,
  expireDumpKey,
  forgetAllDumpKeys,
  hasDumpKey,
  heldDumpKeyCount,
  MAX_DUMP_KEYS,
  newDumpKey,
  openChunk,
} from "../src/server/routes/dumpkeys";

beforeEach(() => forgetAllDumpKeys());

async function sealedFor(resultKey: string, plain: string) {
  await sodium.ready;
  return sodium.crypto_box_seal(
    plain,
    sodium.from_base64(resultKey, sodium.base64_variants.ORIGINAL),
  );
}

describe("dump keys", () => {
  it("opens many chunks for its own user and nobody else", async () => {
    const k = await newDumpKey();
    expect(k.hold("d1", "u1")).toBe(true);
    for (const text of ["one", "two", "three"]) {
      const out = await openChunk("d1", "u1", await sealedFor(k.resultKey, text));
      expect(out && sodium.to_string(out)).toBe(text);
    }
    expect(await openChunk("d1", "u2", await sealedFor(k.resultKey, "x"))).toBeNull();
    expect(await openChunk("nope", "u1", await sealedFor(k.resultKey, "x"))).toBeNull();
  });

  it("a restart, a drop and an expiry all make it unreadable", async () => {
    const k = await newDumpKey();
    k.hold("d1", "u1");
    const sealed = await sealedFor(k.resultKey, "x");
    expireDumpKey("d1");
    expect(hasDumpKey("d1", "u1")).toBe(false);
    expect(await openChunk("d1", "u1", sealed)).toBeNull();
    const k2 = await newDumpKey();
    k2.hold("d2", "u1");
    expect(hasDumpKey("d2", "u1")).toBe(true);
    dropDumpKey("d2");
    expect(hasDumpKey("d2", "u1")).toBe(false);
    forgetAllDumpKeys();
    expect(heldDumpKeyCount()).toBe(0);
  });

  it("refuses to hold more than the cap and a chunk that is not a sealed box", async () => {
    for (let i = 0; i < MAX_DUMP_KEYS; i++)
      expect((await newDumpKey()).hold(`d${i}`, "u")).toBe(true);
    expect((await newDumpKey()).hold("extra", "u")).toBe(false);
    expect(heldDumpKeyCount()).toBe(MAX_DUMP_KEYS);
    expect(await openChunk("d0", "u", new Uint8Array(100))).toBeNull();
  });
});
