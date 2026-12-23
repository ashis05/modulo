import { readFileSync } from "node:fs";
import { runErrorText } from "@web/lib/releases";
import { describe, expect, it } from "vitest";

// Every fixed ReleaseErr* code in contracts/release.go has plain wording in the Migrations pages.
describe("release error wording", () => {
  const src = readFileSync(new URL("../../contracts/release.go", import.meta.url), "utf8");
  const codes = [...src.matchAll(/ReleaseErr\w+\s*=\s*"([a-z_]+)"/g)].map((m) => m[1]);

  it("finds the codes", () => {
    expect(codes.length).toBeGreaterThan(15);
  });

  it.each(codes)("maps %s to its own message", (code) => {
    const text = runErrorText(code);
    expect(text).toBeTruthy();
    expect(text).not.toBe("It failed.");
  });

  it("falls back for an unknown code and null", () => {
    expect(runErrorText("zzz")).toBe("It failed.");
    expect(runErrorText(null)).toBeNull();
  });
});
