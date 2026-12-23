import { sql } from "drizzle-orm";
import type { Tx } from "./db";

// One lock per app for everything that queues work on it: release actions (rollback, restore)
// and builds, redeploys and promotes. Taken inside the transaction, released at its end.
// Lock order everywhere: this one first, then change:<projectId> (the request caps).
export async function lockAppQueue(tx: Tx, appId: string): Promise<void> {
  await tx.execute(sql`select pg_advisory_xact_lock(hashtextextended(${`release:${appId}`}, 0))`);
}
