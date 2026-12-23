import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import sodium from "libsodium-wrappers";
import { afterEach, describe, expect, it } from "vitest";
import {
  acquireStream,
  bodyDigest,
  Coalescer,
  MAX_STREAMS,
  MAX_STREAMS_PER_USER,
  metricsKey,
  openStreams,
  TtlCache,
} from "../src/server/obs/cache";
import { ObsHub } from "../src/server/obs/hub";
import {
  dropResultKey,
  expireResultKey,
  forgetAllResultKeys,
  heldKeyCount,
  KEY_TTL_MS,
  MAX_KEYS,
  newResultKey,
  openMany,
  openOnce,
  sweepKeys,
  touchResultKey,
} from "../src/server/obs/resultkeys";

afterEach(() => forgetAllResultKeys());

function sealTo(resultKey: string, body: unknown): Uint8Array {
  return sodium.crypto_box_seal(
    JSON.stringify(body),
    sodium.from_base64(resultKey, sodium.base64_variants.ORIGINAL),
  );
}

describe("result keys", () => {
  it("opens many sealed bodies with one key, and only for its user", async () => {
    await sodium.ready;
    const k = await newResultKey();
    expect(k.hold("req-1", "alice")).toBe(true);
    for (let i = 0; i < 3; i++) {
      const out = await openMany<{ n: number }>("req-1", "alice", sealTo(k.resultKey, { n: i }));
      expect(out).toEqual({ kind: "ok", body: { n: i } });
    }
    expect((await openMany("req-1", "bob", sealTo(k.resultKey, { n: 1 }))).kind).toBe("lost");
    expect(heldKeyCount()).toBe(1);
  });

  it("will not open a body sealed to another key, or junk", async () => {
    await sodium.ready;
    const a = await newResultKey();
    const b = await newResultKey();
    a.hold("a", "u");
    b.hold("b", "u");
    expect((await openMany("a", "u", sealTo(b.resultKey, { x: 1 }))).kind).toBe("unreadable");
    expect((await openMany("a", "u", new Uint8Array([1, 2, 3]))).kind).toBe("unreadable");
    expect((await openMany("a", "u", new Uint8Array(2 * 1024 * 1024))).kind).toBe("too_large");
  });

  it("accepts 1 MiB of JSON plus the sealing overhead, and not a byte more", async () => {
    await sodium.ready;
    const k = await newResultKey();
    k.hold("big", "u");
    // A JSON object whose text is exactly n bytes.
    const json = (n: number) => `{"a":"${"x".repeat(n - 8)}"}`;
    const seal = (text: string) =>
      sodium.crypto_box_seal(
        text,
        sodium.from_base64(k.resultKey, sodium.base64_variants.ORIGINAL),
      );
    const exact = seal(json(1024 * 1024));
    expect(exact.length).toBe(1024 * 1024 + sodium.crypto_box_SEALBYTES);
    expect((await openMany("big", "u", exact)).kind).toBe("ok");
    expect((await openMany("big", "u", seal(json(1024 * 1024 + 1)))).kind).toBe("too_large");
  });

  it("openOnce forgets the key", async () => {
    const k = await newResultKey();
    k.hold("r", "u");
    expect((await openOnce("r", "u", sealTo(k.resultKey, { ok: 1 }))).kind).toBe("ok");
    expect(heldKeyCount()).toBe(0);
    expect((await openOnce("r", "u", sealTo(k.resultKey, { ok: 1 }))).kind).toBe("lost");
  });

  it("wipes a key at expiry, and a restart loses them on purpose", async () => {
    const k = await newResultKey();
    k.hold("r", "u");
    expireResultKey("r");
    expect((await openMany("r", "u", sealTo(k.resultKey, {}))).kind).toBe("lost");
    expect(heldKeyCount()).toBe(0);

    const k2 = await newResultKey();
    k2.hold("r2", "u");
    sweepKeys(Date.now() + KEY_TTL_MS + 1);
    expect(heldKeyCount()).toBe(0);

    const k3 = await newResultKey();
    k3.hold("r3", "u");
    forgetAllResultKeys(); // a panel restart
    expect((await openMany("r3", "u", sealTo(k3.resultKey, {}))).kind).toBe("lost");
  });

  it("zeroes the private key when it expires", async () => {
    const spy: Uint8Array[] = [];
    const orig = sodium.memzero;
    (sodium as { memzero: (b: Uint8Array) => void }).memzero = (b) => {
      spy.push(b);
      orig(b);
    };
    try {
      const k = await newResultKey();
      k.hold("w", "u");
      sweepKeys(Date.now() + KEY_TTL_MS + 1);
    } finally {
      (sodium as { memzero: (b: Uint8Array) => void }).memzero = orig;
    }
    expect(spy).toHaveLength(1);
    expect(spy[0]?.every((x) => x === 0)).toBe(true);
  });

  it("renews a live key with touch, but only for its user, and never past the hard stop", async () => {
    const k = await newResultKey();
    k.hold("t", "u");
    expect(touchResultKey("t", "u")).toBe(true);
    expect(touchResultKey("t", "other")).toBe(false);
    expect(touchResultKey("missing", "u")).toBe(false);
    sweepKeys(Date.now() + 36 * 60_000);
    expect(heldKeyCount()).toBe(0);
  });

  it("holds at most MAX_KEYS", async () => {
    for (let i = 0; i < MAX_KEYS; i++) {
      const k = await newResultKey();
      expect(k.hold(`k${i}`, "u")).toBe(true);
    }
    const extra = await newResultKey();
    expect(extra.hold("one-too-many", "u")).toBe(false);
    expect(heldKeyCount()).toBe(MAX_KEYS);
    dropResultKey("k0");
    expect((await newResultKey()).hold("fits-now", "u")).toBe(true);
  }, 20_000);
});

describe("caches", () => {
  it("expires the metrics cache after 15 s and bounds its size", () => {
    const c = new TtlCache<number>(15_000, 3);
    c.set("a", 1, 0);
    expect(c.get("a", 14_999)).toBe(1);
    expect(c.get("a", 15_000)).toBeUndefined();
    for (let i = 0; i < 10; i++) c.set(`k${i}`, i, 0);
    expect(c.size).toBeLessThanOrEqual(3);
  });

  it("never serves one target's or range's metrics for another", () => {
    const c = new TtlCache<string>(15_000, 10);
    c.set(metricsKey("app", "id-1", "1h"), "app-1h");
    expect(c.get(metricsKey("app", "id-1", "24h"))).toBeUndefined();
    expect(c.get(metricsKey("app", "id-2", "1h"))).toBeUndefined();
    expect(c.get(metricsKey("database", "id-1", "1h"))).toBeUndefined();
    expect(c.get(metricsKey("app", "id-1", "1h"))).toBe("app-1h");
  });

  it("coalesces identical requests inside 2 s, and aborts when the last waiter leaves", async () => {
    const co = new Coalescer<number>();
    let started = 0;
    const start = (signal: AbortSignal) => {
      started++;
      return new Promise<number>((resolve) => {
        signal.addEventListener("abort", () => resolve(-1));
        setTimeout(() => resolve(1), 20);
      });
    };
    const a = co.join("k", start, 1000);
    const b = co.join("k", start, 1500);
    expect(started).toBe(1);
    expect(a).toBe(b);
    expect(a.waiters).toBe(2);
    const c = co.join("k", start, 3001); // older than 2 s: a new request
    expect(started).toBe(2);
    expect(c).not.toBe(a);

    co.leave(a);
    expect(a.ctrl.signal.aborted).toBe(false);
    co.leave(a);
    expect(a.ctrl.signal.aborted).toBe(true);
    expect(await a.promise).toBe(-1);
    await c.promise;
  });

  it("keys a request by user, target and body", () => {
    const k = bodyDigest("u", "t", '{"a":1}');
    expect(k).toBe(bodyDigest("u", "t", '{"a":1}'));
    expect(k).not.toBe(bodyDigest("v", "t", '{"a":1}'));
    expect(k).not.toBe(bodyDigest("u", "x", '{"a":1}'));
    expect(k).not.toBe(bodyDigest("u", "t", '{"a":2}'));
    expect(k).toMatch(/^[0-9a-f]{64}$/);
  });

  it("counts streams per user and per process, and releases once", () => {
    const rel: (() => void)[] = [];
    for (let i = 0; i < MAX_STREAMS_PER_USER; i++) {
      const r = acquireStream("u1");
      expect(r).not.toBeNull();
      rel.push(r as () => void);
    }
    expect(acquireStream("u1")).toBeNull();
    // other users are fine until the process cap
    let n = rel.length;
    let u = 0;
    for (; n < MAX_STREAMS; n++) {
      const r = acquireStream(`other-${Math.floor(u++ / MAX_STREAMS_PER_USER)}`);
      expect(r).not.toBeNull();
      rel.push(r as () => void);
    }
    expect(openStreams().total).toBe(MAX_STREAMS);
    expect(acquireStream("fresh")).toBeNull();
    const first = rel[0] as () => void;
    first();
    first(); // a second release does nothing
    expect(openStreams().total).toBe(MAX_STREAMS - 1);
    expect(acquireStream("fresh")).not.toBeNull();
    for (const r of rel) r();
  });
});

describe("hub", () => {
  function fakeListen() {
    const state = {
      starts: 0,
      onNotify: (_: string) => {},
      onListen: () => {},
      fail: false,
      closed: 0,
    };
    const listen = async (n: (p: string) => void, l: () => void) => {
      state.starts++;
      if (state.fail) throw new Error("down");
      state.onNotify = n;
      state.onListen = l;
      l();
      return async () => {
        state.closed++;
      };
    };
    return { state, listen };
  }

  it("wakes only the subscribers of the id in the notification", async () => {
    const { state, listen } = fakeListen();
    const hub = new ObsHub(listen);
    let a = 0;
    let b = 0;
    await hub.subscribe("a", () => a++);
    await hub.subscribe("b", () => b++);
    const base = { a, b };
    state.onNotify("a");
    expect(a - base.a).toBe(1);
    expect(b - base.b).toBe(0);
    expect(state.starts).toBe(1);
  });

  it("pokes everyone again when the connection comes back", async () => {
    const { state, listen } = fakeListen();
    const hub = new ObsHub(listen);
    let n = 0;
    await hub.subscribe("a", () => n++);
    const before = n;
    state.onListen(); // reconnect: notifications were lost meanwhile
    expect(n - before).toBe(1);
  });

  it("wakes a stream waiting on the id and stops waiting on unsubscribe", async () => {
    const { state, listen } = fakeListen();
    const hub = new ObsHub(listen);
    let ready = false;
    const t0 = Date.now();
    const waiting = hub.waitFor("x", 5000, async () => ready);
    await new Promise((r) => setTimeout(r, 30));
    ready = true;
    state.onNotify("x");
    expect(await waiting).toBe(true);
    expect(Date.now() - t0).toBeLessThan(900);
    expect(hub.subscribers).toBe(0);
  });

  it("gives up at the deadline and on abort, and retries LISTEN at the next subscriber", async () => {
    const { state, listen } = fakeListen();
    const hub = new ObsHub(listen);
    state.fail = true;
    expect(await hub.waitFor("x", 50, async () => false)).toBe(false);
    expect(state.starts).toBe(1);
    state.fail = false;
    const ctl = new AbortController();
    const p = hub.waitFor("y", 5000, async () => false, ctl.signal);
    setTimeout(() => ctl.abort(), 30);
    expect(await p).toBe(false);
    expect(state.starts).toBe(2);
    await hub.close();
    expect(state.closed).toBe(1);
  });
});

describe("what the panel server may know", () => {
  const dir = join(__dirname, "../src/server");
  const files = (d: string): string[] =>
    readdirSync(d, { withFileTypes: true }).flatMap((e) =>
      e.isDirectory() ? files(join(d, e.name)) : e.name.endsWith(".ts") ? [join(d, e.name)] : [],
    );

  it("has no Loki, Prometheus, Docker or monitoring setting in its config", () => {
    const cfg = readFileSync(join(dir, "config.ts"), "utf8");
    expect(cfg).not.toMatch(/loki|prometheus|monitoring|docker|OBS_/i);
  });

  it("never imports a Docker, Loki or Prometheus client, and does not log in the obs code", () => {
    for (const f of [...files(join(dir, "obs")), join(dir, "routes/obs.ts")]) {
      const src = readFileSync(f, "utf8");
      const imports = src
        .split("\n")
        .filter((l) => /^\s*(import|} from)\b/.test(l))
        .join("\n");
      expect(imports, f).not.toMatch(/docker|loki|prometheus/i);
      expect(src, f).not.toMatch(/docker\.sock|LOKI_URL|PROMETHEUS_URL/);
      // the only allowed console call is the fixed-name internal error line
      const logs = src.match(/console\.\w+\(/g) ?? [];
      expect(logs.length, f).toBeLessThanOrEqual(1);
    }
  });
});
