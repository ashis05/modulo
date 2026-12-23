import { createHash } from "node:crypto";

// Mirrors agent/internal/backup/schedule.go (LastSlot, SlotOffset) and source.go:
// a database's nightly backup starts at 20:30 UTC plus a stable offset inside a
// 3 hour window, derived from its id. The page shows "around <time>" from this;
// the agent's own schedule is the truth, and a Go test pins the same numbers.
export const SLOT_HOUR = 20;
export const SLOT_MINUTE = 30;
export const SLOT_WINDOW_MS = 3 * 60 * 60 * 1000;

const NS_PER_MS = 1_000_000n;

// Milliseconds into the window (the Go code works in nanoseconds; the page does not need them).
export function slotOffsetMs(databaseId: string): number {
  const sum = createHash("sha256").update(databaseId).digest();
  const n = sum.readBigUInt64BE(0);
  const windowNs = BigInt(SLOT_WINDOW_MS) * NS_PER_MS;
  return Number((n % windowNs) / NS_PER_MS);
}

// The next time the schedule would start this database's backup, after `now`.
export function nextBackupAt(databaseId: string, now: Date): Date {
  const day = Date.UTC(
    now.getUTCFullYear(),
    now.getUTCMonth(),
    now.getUTCDate(),
    SLOT_HOUR,
    SLOT_MINUTE,
  );
  const offset = slotOffsetMs(databaseId);
  for (const d of [day, day + 24 * 3600 * 1000]) {
    if (d + offset > now.getTime()) return new Date(d + offset);
  }
  return new Date(day + 24 * 3600 * 1000 + offset);
}
