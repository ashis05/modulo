import { nextBackupAt, slotOffsetMs } from "@server/backupslot";
import { restoreInput, restoreSealedBytes } from "@server/routes/backups";
import { backupErrorText, formatBytes, laptopCommands, restoreErrorText } from "@web/lib/backups";
import { describe, expect, it } from "vitest";

describe("the backup slot mirrors the agent's", () => {
  it("gives the offsets the Go code gives (SlotOffset, in ms)", () => {
    // Printed by agent/internal/backup SlotOffset(id, 3h).
    expect(slotOffsetMs("0190a3f2-1111-7222-8333-444455556666")).toBe(6805015);
    expect(slotOffsetMs("11111111-2222-3333-4444-555555555555")).toBe(73175);
  });
  it("is the next 20:30 UTC plus the offset", () => {
    const id = "11111111-2222-3333-4444-555555555555";
    const before = new Date(Date.UTC(2026, 11, 10, 12, 0));
    expect(nextBackupAt(id, before).getTime()).toBe(Date.UTC(2026, 11, 10, 20, 30) + 73175);
    const after = new Date(Date.UTC(2026, 11, 10, 22, 0));
    expect(nextBackupAt(id, after).getTime()).toBe(Date.UTC(2026, 11, 11, 20, 30) + 73175);
  });
});

describe("restore input", () => {
  it("accepts only a sealed blob of a plausible size", () => {
    expect(restoreSealedBytes("AAAA")).toBeNull();
    expect(restoreSealedBytes("!!!!")).toBeNull();
    expect(restoreSealedBytes(Buffer.alloc(150, 1).toString("base64"))).not.toBeNull();
    expect(restoreSealedBytes(Buffer.alloc(900, 1).toString("base64"))).toBeNull();
  });
  it("needs a uuid backup id and a key", () => {
    const ok = {
      backupId: crypto.randomUUID(),
      target: "scratch",
      confirm: "restore",
      key: { sealed: "x", keyId: "k" },
    };
    expect(restoreInput.safeParse(ok).success).toBe(true);
    expect(restoreInput.safeParse({ ...ok, backupId: "nope" }).success).toBe(false);
    expect(restoreInput.safeParse({ ...ok, target: "elsewhere" }).success).toBe(false);
  });
});

describe("page text", () => {
  it("has a sentence for every code a backup or restore can end with", () => {
    for (const c of ["empty", "rls_forced", "busy", "db_unavailable"]) {
      expect(backupErrorText(c)).not.toBe("The backup failed.");
    }
    for (const c of ["key_mismatch", "key_invalid", "corrupt", "restore_failed", "limit_reached"]) {
      expect(restoreErrorText(c)).not.toBe("The restore failed. Nothing was changed.");
    }
    expect(restoreErrorText("made_up")).toContain("Nothing was changed");
  });
  it("formats sizes and shows the laptop commands", () => {
    expect(formatBytes(null)).toBe("-");
    expect(formatBytes(512)).toBe("512 B");
    expect(formatBytes(5 * 1024 * 1024)).toBe("5.0 MiB");
    expect(laptopCommands()).toContain("age -d -i key.txt backup.sql.gz.age | gunzip | psql");
  });
});
