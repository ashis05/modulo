import { describe, expect, it } from "vitest";
import { spanLabel } from "../src/web/components/Build";

describe("spanLabel", () => {
  it("formats a finished build window", () => {
    expect(spanLabel("2026-01-01T00:00:00Z", "2026-01-01T00:00:04Z")).toBe("4s");
    expect(spanLabel("2026-01-01T00:00:00Z", "2026-01-01T00:02:05Z")).toBe("2m 05s");
  });
  it("shows a dash when a bound is unknown (deduped or unfinished build)", () => {
    expect(spanLabel(null, "2026-01-01T00:00:04Z")).toBe("—");
    expect(spanLabel("2026-01-01T00:00:00Z", null)).toBe("—");
  });
  it("shows a dash for a negative span", () => {
    expect(spanLabel("2026-01-01T00:00:10Z", "2026-01-01T00:00:00Z")).toBe("—");
  });
});
