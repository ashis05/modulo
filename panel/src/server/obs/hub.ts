import postgres from "postgres";
import { config } from "../config";

// One LISTEN connection for the whole process on the `obs_results` channel. The
// agent runs `NOTIFY obs_results, '<request id>'` after it stores a result or a
// tail batch, and when a request ends. The payload is the request id and nothing
// else, so no log text can travel through here. Waiters register for one id and
// are woken; they then read the database themselves.

type Wake = () => void;
export type Listen = (
  onNotify: (payload: string) => void,
  onListen: () => void,
) => Promise<() => Promise<void>>;

const realListen: Listen = async (onNotify, onListen) => {
  const sql = postgres(config().databaseUrl, { max: 1, onnotice: () => {} });
  try {
    await sql.listen("obs_results", onNotify, onListen);
  } catch (e) {
    await sql.end({ timeout: 1 }).catch(() => {});
    throw e;
  }
  return async () => {
    await sql.end({ timeout: 1 }).catch(() => {});
  };
};

export class ObsHub {
  private subs = new Map<string, Set<Wake>>();
  private ready: Promise<void> | null = null;
  private stop: (() => Promise<void>) | null = null;

  constructor(private listen: Listen = realListen) {}

  private start(): Promise<void> {
    this.ready ??= (async () => {
      try {
        this.stop = await this.listen(
          (id) => this.wake(id),
          // Runs on every (re)connect. Notifications sent while the connection
          // was down are lost, so poke everyone to look again.
          () => this.wakeAll(),
        );
      } catch {
        this.ready = null; // try again at the next subscriber
        throw new Error("listen_failed");
      }
    })();
    return this.ready;
  }

  private wake(id: string) {
    for (const fn of this.subs.get(id) ?? []) fn();
  }

  private wakeAll() {
    for (const set of this.subs.values()) for (const fn of set) fn();
  }

  get subscribers(): number {
    let n = 0;
    for (const s of this.subs.values()) n += s.size;
    return n;
  }

  // Resolves once LISTEN is active (or has failed: waiters also re-check on a
  // timer, so a dead hub only costs latency).
  async subscribe(id: string, fn: Wake): Promise<() => void> {
    await this.start().catch(() => {});
    const set = this.subs.get(id) ?? new Set<Wake>();
    this.subs.set(id, set);
    set.add(fn);
    return () => {
      set.delete(fn);
      if (set.size === 0 && this.subs.get(id) === set) this.subs.delete(id);
    };
  }

  // Waits until `done()` is true or `ms` pass. `done` runs after every wake and at
  // least once a second, so a lost notification costs at most a second.
  async waitFor(
    id: string,
    ms: number,
    done: () => Promise<boolean>,
    signal?: AbortSignal,
  ): Promise<boolean> {
    let wake: Wake = () => {};
    let poked = false;
    const onAbort = () => wake();
    signal?.addEventListener("abort", onAbort, { once: true });
    const off = await this.subscribe(id, () => {
      poked = true;
      wake();
    });
    const deadline = Date.now() + ms;
    try {
      for (;;) {
        poked = false;
        if (await done()) return true;
        if (signal?.aborted) return false;
        const left = deadline - Date.now();
        if (left <= 0) return false;
        if (poked) continue;
        await new Promise<void>((resolve) => {
          const t = setTimeout(resolve, Math.min(left, 1000));
          wake = () => {
            clearTimeout(t);
            resolve();
          };
        });
      }
    } finally {
      signal?.removeEventListener("abort", onAbort);
      off();
    }
  }

  async close(): Promise<void> {
    const s = this.stop;
    this.stop = null;
    this.ready = null;
    await s?.();
  }
}

export const obsHub = new ObsHub();
