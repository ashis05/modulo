import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { runErrorText, systemLostKeyWarning } from "../src/web/lib/systemBackup";

describe("system backup page words", () => {
  it("the lost-key warning names both keys when there are two", () => {
    const w = systemLostKeyWarning("aaaaaaaaaaaa", "bbbbbbbbbbbb", false);
    expect(w).toContain("aaaaaaaaaaaa");
    expect(w).toContain("bbbbbbbbbbbb");
    expect(w).toMatch(/sealed env var/);
  });
  it("warns about the single key when both are equal", () => {
    const w = systemLostKeyWarning("aaaaaaaaaaaa", "aaaaaaaaaaaa", true);
    expect(w).toContain("one key");
    expect(w).toContain("one stolen copy");
  });
  it("every run error code the agent can record has plain words", () => {
    for (const c of [
      "dump_failed",
      "upload_failed",
      "too_large",
      "timeout",
      "busy",
      "interrupted",
      "internal",
    ]) {
      expect(runErrorText(c)).not.toBe("The backup failed.");
    }
    expect(runErrorText("something_new")).toBe("The backup failed.");
  });
  it("the page never reads a credential back: no field of the API types holds one", () => {
    const route = readFileSync(
      new URL("../src/server/routes/system-backup.ts", import.meta.url),
      "utf8",
    );
    const view = route.slice(
      route.indexOf("export type SystemBackupView"),
      route.indexOf("const credentialsInput"),
    );
    expect(view).not.toMatch(/sealed|keyId|secret/i);
    // Reads select named columns, never the sealed credentials.
    const cols = route.slice(
      route.indexOf("const columns = {"),
      route.indexOf("async function openJob"),
    );
    expect(cols).not.toMatch(/sealedCredentials|keyId/);
  });
});
