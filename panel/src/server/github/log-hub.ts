import postgres from "postgres";
import { config } from "../config";

// One LISTEN connection for the whole process. Streams register interest in
// a build id; a notification on `build_logs` (payload: the build id) wakes
// only those streams. The agent sends the notification after each batch of
// lines and once more when a build ends.

type Wake = () => void;

export const MAX_STREAMS = 50;

class LogHub {
  constructor(private channel: string) {}

  private subs = new Map<string, Set<Wake>>();
  private ready: Promise<void> | null = null;
  open = 0;

  private start(): Promise<void> {
    this.ready ??= (async () => {
      const sql = postgres(config().databaseUrl, { max: 1, onnotice: () => {} });
      try {
        await sql.listen(
          this.channel,
          (payload) => this.wake(payload),
          // Runs on every (re)connect. Notifications sent while the connection
          // was down are lost, so poke everyone to look again.
          () => this.wakeAll(),
        );
      } catch (err) {
        this.ready = null; // try again at the next subscriber
        await sql.end({ timeout: 1 }).catch(() => {});
        throw err;
      }
    })();
    return this.ready;
  }

  private wake(buildId: string) {
    for (const fn of this.subs.get(buildId) ?? []) fn();
  }

  private wakeAll() {
    for (const set of this.subs.values()) for (const fn of set) fn();
  }

  // Resolves once LISTEN is active, so the caller can replay from the table
  // afterwards without missing a line. If LISTEN can't start, the stream still
  // works: it re-reads on its keepalive timer.
  async subscribe(buildId: string, fn: Wake): Promise<() => void> {
    await this.start().catch(() => {});
    const set = this.subs.get(buildId) ?? new Set<Wake>();
    this.subs.set(buildId, set);
    set.add(fn);
    return () => {
      set.delete(fn);
      if (set.size === 0 && this.subs.get(buildId) === set) this.subs.delete(buildId);
    };
  }
}

export const logHub = new LogHub("build_logs");
// The same hub on the `deploy_logs` channel (payload: the deployment id).
export const deployLogHub = new LogHub("deploy_logs");
