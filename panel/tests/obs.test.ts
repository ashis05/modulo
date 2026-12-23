import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import {
  LOG_RANGE_SECONDS,
  LOG_RANGES,
  METRIC_RANGES,
  METRIC_STEPS,
  SEARCH_MAX_CHARS,
  TAIL_PER_TARGET,
  TAIL_PER_USER,
  TAIL_TOTAL,
  validSearch,
} from "../src/shared/obs";

type Vectors = {
  valid: { input: string; ok: boolean }[];
  longest: { chars: number; ok: boolean };
  tooLong: { chars: number; ok: boolean };
};

const v: Vectors = JSON.parse(
  readFileSync(new URL("../../contracts/testdata/obs-search.json", import.meta.url), "utf8"),
);

describe("validSearch (shared vectors with Go)", () => {
  it.each(v.valid)("$input", ({ input, ok }) => {
    expect(validSearch(input)).toBe(ok);
  });

  it("counts characters, not bytes", () => {
    expect(validSearch("é".repeat(v.longest.chars))).toBe(v.longest.ok);
    expect(validSearch("é".repeat(v.tooLong.chars))).toBe(v.tooLong.ok);
    expect(validSearch("😀".repeat(SEARCH_MAX_CHARS))).toBe(true);
    expect(SEARCH_MAX_CHARS).toBe(v.longest.chars);
  });
});

describe("limits", () => {
  const go = readFileSync(new URL("../../contracts/obs.go", import.meta.url), "utf8");
  const num = (name: string) =>
    Number(new RegExp(`${name}\\s*=\\s*([0-9_]+)`).exec(go)?.[1]?.replaceAll("_", ""));

  it("match contracts/obs.go", () => {
    expect(TAIL_PER_USER).toBe(num("ObsTailPerUser"));
    expect(TAIL_PER_TARGET).toBe(num("ObsTailPerTarget"));
    expect(TAIL_TOTAL).toBe(num("ObsTailTotal"));
    expect(SEARCH_MAX_CHARS).toBe(num("ObsSearchMaxChars"));
  });

  it("range lists match contracts/obs.go", () => {
    const list = (name: string) =>
      [
        ...(new RegExp(`${name}\\s*=\\s*\\[\\]string\\{([^}]*)\\}`).exec(go)?.[1] ?? "").matchAll(
          /"([^"]+)"/g,
        ),
      ].map((m) => m[1]);
    expect(list("ObsLogRanges")).toEqual([...LOG_RANGES]);
    expect(list("ObsMetricRanges")).toEqual([...METRIC_RANGES]);
  });

  it("keeps every metric series under 400 points and every rate window at two samples or more", () => {
    for (const r of METRIC_RANGES) {
      const { seconds, step, rateWindow } = METRIC_STEPS[r];
      expect(seconds / step).toBeLessThanOrEqual(400);
      expect(rateWindow).toBeGreaterThanOrEqual(Math.max(step, 90));
      expect(LOG_RANGE_SECONDS[r]).toBe(seconds);
    }
  });
});
